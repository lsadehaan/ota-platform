package pgstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"ota-platform/internal/db"
	"ota-platform/internal/store"
)

// QueryStore implements controlplane.QueryStore backed by Postgres/TimescaleDB.
//
// card_execution_states is append-only: the latest row per (campaign, card)
// is the card's state (view campaign_card_latest) and campaign_stats is a view
// over it, so the store only ever inserts state rows. Methods that take a tx
// run in the caller's transaction (nil = their own statement).
type QueryStore struct {
	db *gorm.DB
}

// NewQueryStore creates a new Postgres-backed QueryStore.
func NewQueryStore(database *gorm.DB) *QueryStore {
	return &QueryStore{db: database}
}

func (s *QueryStore) conn(ctx context.Context, tx *gorm.DB) *gorm.DB {
	if tx != nil {
		return tx.WithContext(ctx)
	}
	return s.db.WithContext(ctx)
}

func statsFromRow(row db.CampaignStatsRow) store.CampaignStats {
	return store.CampaignStats{
		Total:      row.Total,
		Pending:    row.Pending,
		Queued:     row.Queued,
		InProgress: row.InProgress,
		Completed:  row.Completed,
		Failed:     row.Failed,
		Unknown:    row.Unknown,
		Skipped:    row.Skipped,
	}
}

// CampaignStats reads the campaign_stats view for one campaign (zero if the
// campaign has no card states yet).
func (s *QueryStore) CampaignStats(ctx context.Context, campaignID uuid.UUID) (store.CampaignStats, error) {
	var rows []db.CampaignStatsRow
	if err := s.db.WithContext(ctx).Where("campaign_id = ?", campaignID).Limit(1).Find(&rows).Error; err != nil {
		return store.CampaignStats{}, fmt.Errorf("read campaign stats: %w", err)
	}
	if len(rows) == 0 {
		return store.CampaignStats{}, nil
	}
	return statsFromRow(rows[0]), nil
}

// CampaignStatsBatch reads stats for several campaigns in one query.
func (s *QueryStore) CampaignStatsBatch(ctx context.Context, campaignIDs []uuid.UUID) (map[uuid.UUID]store.CampaignStats, error) {
	out := make(map[uuid.UUID]store.CampaignStats, len(campaignIDs))
	if len(campaignIDs) == 0 {
		return out, nil
	}
	var rows []db.CampaignStatsRow
	if err := s.db.WithContext(ctx).Where("campaign_id IN ?", campaignIDs).Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("batch read campaign stats: %w", err)
	}
	for _, row := range rows {
		out[row.CampaignID] = statsFromRow(row)
	}
	return out, nil
}

type campaignCardRow struct {
	CardID      uuid.UUID  `gorm:"column:card_id"`
	ICCID       string     `gorm:"column:iccid"`
	IMSI        string     `gorm:"column:imsi"`
	MSISDN      string     `gorm:"column:msisdn"`
	Status      string     `gorm:"column:status"`
	CurrentStep int        `gorm:"column:current_step"`
	RetryCount  int        `gorm:"column:retry_count"`
	LastMsgID   *uuid.UUID `gorm:"column:last_msg_id"`
	LastError   string     `gorm:"column:last_error"`
	UpdatedAt   time.Time  `gorm:"column:updated_at"`
	PoR         []byte     `gorm:"column:por"`
}

// ListCampaignCards returns one page of the latest card states of a
// campaign, ordered by ICCID, with the PoR of each card's last message.
func (s *QueryStore) ListCampaignCards(ctx context.Context, filter store.CampaignCardFilter) ([]store.CampaignCardView, int64, error) {
	if filter.Page <= 0 {
		filter.Page = 1
	}
	if filter.PageSize <= 0 {
		filter.PageSize = 20
	}
	where := "l.campaign_id = ?"
	args := []any{filter.CampaignID}
	if len(filter.Statuses) > 0 {
		where += " AND l.status IN ?"
		args = append(args, filter.Statuses)
	}

	var total int64
	if err := s.db.WithContext(ctx).Raw(
		"SELECT count(*) FROM campaign_card_latest l JOIN cards c ON c.id = l.card_id WHERE "+where, args...,
	).Scan(&total).Error; err != nil {
		return nil, 0, fmt.Errorf("count campaign cards: %w", err)
	}

	var rows []campaignCardRow
	q := `
		SELECT l.card_id, c.iccid, c.imsi, c.msisdn, l.status, l.current_step, l.retry_count,
		       l.last_msg_id, COALESCE(l.last_error, '') AS last_error, l.updated_at, COALESCE(l.por, m.por) AS por
		FROM campaign_card_latest l
		JOIN cards c ON c.id = l.card_id
		LEFT JOIN LATERAL (
			SELECT mh.por FROM message_history mh WHERE mh.id = l.last_msg_id LIMIT 1
		) m ON l.last_msg_id IS NOT NULL
		WHERE ` + where + `
		ORDER BY c.iccid
		LIMIT ? OFFSET ?`
	args = append(args, filter.PageSize, (filter.Page-1)*filter.PageSize)
	if err := s.db.WithContext(ctx).Raw(q, args...).Scan(&rows).Error; err != nil {
		return nil, 0, fmt.Errorf("list campaign cards: %w", err)
	}

	out := make([]store.CampaignCardView, 0, len(rows))
	for _, r := range rows {
		v := store.CampaignCardView{
			CardID:      r.CardID,
			ICCID:       r.ICCID,
			IMSI:        r.IMSI,
			MSISDN:      r.MSISDN,
			Status:      r.Status,
			CurrentStep: r.CurrentStep,
			RetryCount:  r.RetryCount,
			LastMsgID:   r.LastMsgID,
			LastError:   r.LastError,
			UpdatedAt:   r.UpdatedAt,
		}
		if len(r.PoR) > 0 {
			v.PoR = json.RawMessage(r.PoR)
		}
		out = append(out, v)
	}
	return out, total, nil
}

// ListCardStates returns the latest state of the cards of a campaign whose
// persisted status is one of statuses.
func (s *QueryStore) ListCardStates(ctx context.Context, tx *gorm.DB, campaignID uuid.UUID, statuses []string) ([]store.CardStateView, error) {
	var rows []struct {
		CardID      uuid.UUID `gorm:"column:card_id"`
		Status      string    `gorm:"column:status"`
		CurrentStep int       `gorm:"column:current_step"`
		RetryCount  int       `gorm:"column:retry_count"`
	}
	if err := s.conn(ctx, tx).Raw(`
		SELECT card_id, status, current_step, retry_count
		FROM campaign_card_latest
		WHERE campaign_id = ? AND status IN ?
		ORDER BY card_id`, campaignID, statuses).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("list card states: %w", err)
	}
	out := make([]store.CardStateView, 0, len(rows))
	for _, r := range rows {
		out = append(out, store.CardStateView{CardID: r.CardID, Status: r.Status, CurrentStep: r.CurrentStep, RetryCount: r.RetryCount})
	}
	return out, nil
}

// InitializeCampaign appends the first state row (pending, transition_seq 0,
// current_step = initialStep) for each card. Existing rows are left alone, so
// it is idempotent.
func (s *QueryStore) InitializeCampaign(ctx context.Context, tx *gorm.DB, campaignID uuid.UUID, cardIDs []uuid.UUID, initialStep int, updatedAt time.Time) error {
	const batchSize = 500
	conn := s.conn(ctx, tx)
	for i := 0; i < len(cardIDs); i += batchSize {
		chunk := cardIDs[i:min(i+batchSize, len(cardIDs))]
		var values strings.Builder
		args := make([]any, 0, len(chunk)*4)
		for j, cardID := range chunk {
			if j > 0 {
				values.WriteString(",")
			}
			values.WriteString("(?,?,'pending',?,0,0,?)")
			args = append(args, cardID, campaignID, initialStep, updatedAt)
		}
		if err := conn.Exec(
			"INSERT INTO card_execution_states (card_id, campaign_id, status, current_step, retry_count, transition_seq, updated_at) VALUES "+
				values.String()+" ON CONFLICT (card_id, campaign_id, transition_seq) DO NOTHING",
			args...,
		).Error; err != nil {
			return fmt.Errorf("insert initial card states: %w", err)
		}
	}
	return nil
}

// AbortCampaign appends a skipped row (last_error "aborted") for every card
// that is not in a final state, and releases the campaign's card
// leases. It returns the number of skipped cards.
func (s *QueryStore) AbortCampaign(ctx context.Context, tx *gorm.DB, campaignID uuid.UUID, updatedAt time.Time) (int, error) {
	conn := s.conn(ctx, tx)
	res := conn.Exec(`
		INSERT INTO card_execution_states
			(card_id, campaign_id, status, current_step, retry_count, last_msg_id, last_smpp_id, last_error, transition_seq, updated_at)
		SELECT card_id, campaign_id, 'skipped', current_step, retry_count, last_msg_id, last_smpp_id, 'aborted', transition_seq + 1, ?
		FROM campaign_card_latest
		WHERE campaign_id = ? AND status NOT IN ('completed', 'failed', 'unknown', 'skipped')`,
		updatedAt, campaignID)
	if res.Error != nil {
		return 0, fmt.Errorf("skip card states: %w", res.Error)
	}
	if err := conn.Exec("DELETE FROM card_leases WHERE campaign_id = ?", campaignID).Error; err != nil {
		return 0, fmt.Errorf("release card leases: %w", err)
	}
	return int(res.RowsAffected), nil
}

// ResetFailedCards appends a pending row (retry_count 0, no error) at step
// for every card whose latest state is failed, and returns their IDs.
func (s *QueryStore) ResetFailedCards(ctx context.Context, tx *gorm.DB, campaignID uuid.UUID, step int, updatedAt time.Time) ([]uuid.UUID, error) {
	var rows []struct {
		CardID uuid.UUID `gorm:"column:card_id"`
	}
	if err := s.conn(ctx, tx).Raw(`
		INSERT INTO card_execution_states
			(card_id, campaign_id, status, current_step, retry_count, last_msg_id, last_smpp_id, last_error, transition_seq, updated_at)
		SELECT card_id, campaign_id, 'pending', ?, 0, NULL, '', '', transition_seq + 1, ?
		FROM campaign_card_latest
		WHERE campaign_id = ? AND status = 'failed'
		RETURNING card_id`, step, updatedAt, campaignID).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("reset failed cards: %w", err)
	}
	ids := make([]uuid.UUID, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.CardID)
	}
	return ids, nil
}

// GetCardState reads the latest execution state of a card in any campaign.
func (s *QueryStore) GetCardState(ctx context.Context, cardID uuid.UUID) (*store.CardStateRecord, error) {
	var rows []db.CardExecutionState
	if err := s.db.WithContext(ctx).
		Where("card_id = ?", cardID).
		Order("updated_at DESC, transition_seq DESC").
		Limit(1).
		Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("get card state: %w", err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	row := rows[0]
	return &store.CardStateRecord{
		CardID:            row.CardID,
		CampaignID:        &row.CampaignID,
		Status:            row.Status,
		CurrentStep:       row.CurrentStep,
		RetryCount:        row.RetryCount,
		LastMsgID:         row.LastMsgID,
		LastSMPPMessageID: row.LastSMPPID,
		LastErrorText:     row.LastError,
		UpdatedAt:         row.UpdatedAt,
	}, nil
}

// ---------- Message queries (message_history hypertable) ----------

type messageRow struct {
	ID             uuid.UUID  `gorm:"column:id"`
	CampaignID     *uuid.UUID `gorm:"column:campaign_id"`
	CardID         uuid.UUID  `gorm:"column:card_id"`
	MSISDN         string     `gorm:"column:msisdn"`
	ICCID          string     `gorm:"column:iccid"`
	Direction      string     `gorm:"column:direction"`
	Status         string     `gorm:"column:status"`
	SMPPMessageID  *string    `gorm:"column:smpp_message_id"`
	DLRStatus      *string    `gorm:"column:dlr_status"`
	CounterHex     *string    `gorm:"column:counter_hex"`
	RawPayload     []byte     `gorm:"column:raw_payload"`
	SecuredPayload []byte     `gorm:"column:secured_payload"`
	DeliverReport  []byte     `gorm:"column:deliver_report"`
	ErrorCode      *string    `gorm:"column:error_code"`
	MTID           *uuid.UUID `gorm:"column:mt_id"`
	MOID           *uuid.UUID `gorm:"column:mo_id"`
	Transport      *string    `gorm:"column:transport"`
	ServingNode    *string    `gorm:"column:serving_node"`
	PoR            []byte     `gorm:"column:por"`
	CreatedAt      time.Time  `gorm:"column:created_at"`
	UpdatedAt      time.Time  `gorm:"column:updated_at"`
}

const messageSelect = `
	SELECT m.id, m.campaign_id, m.card_id, COALESCE(m.msisdn, c.msisdn, '') AS msisdn,
	       COALESCE(c.iccid, '') AS iccid, m.direction, m.status, m.smpp_message_id,
	       m.dlr_status, m.counter_hex, m.raw_payload, m.secured_payload, m.deliver_report,
	       m.error_code, m.mt_id, m.mo_id, m.transport, m.serving_node, m.por, m.created_at, m.updated_at
	FROM message_history m
	LEFT JOIN cards c ON c.id = m.card_id`

func (r messageRow) record() store.MessageRecord {
	rec := store.MessageRecord{
		ID:             r.ID,
		CampaignID:     r.CampaignID,
		CardID:         r.CardID,
		MSISDN:         r.MSISDN,
		ICCID:          r.ICCID,
		Direction:      r.Direction,
		Status:         r.Status,
		SMPPMessageID:  r.SMPPMessageID,
		DLRStatus:      r.DLRStatus,
		CounterHex:     r.CounterHex,
		RawPayload:     r.RawPayload,
		SecuredPayload: r.SecuredPayload,
		DeliverReport:  r.DeliverReport,
		ErrorCode:      r.ErrorCode,
		MTID:           r.MTID,
		MOID:           r.MOID,
		Transport:      r.Transport,
		ServingNode:    r.ServingNode,
		CreatedAt:      r.CreatedAt,
		UpdatedAt:      r.UpdatedAt,
	}
	if len(r.PoR) > 0 {
		rec.PoR = json.RawMessage(r.PoR)
	}
	return rec
}

func records(rows []messageRow) []store.MessageRecord {
	out := make([]store.MessageRecord, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.record())
	}
	return out
}

// GetMessage retrieves a single message by ID (nil if unknown).
func (s *QueryStore) GetMessage(ctx context.Context, msgID uuid.UUID) (*store.MessageRecord, error) {
	var rows []messageRow
	if err := s.db.WithContext(ctx).Raw(messageSelect+" WHERE m.id = ? LIMIT 1", msgID).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("get message: %w", err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	rec := rows[0].record()
	return &rec, nil
}

// ListMessages returns one page of messages matching the filter, newest first.
func (s *QueryStore) ListMessages(ctx context.Context, filter store.MessageFilter) ([]store.MessageRecord, int64, error) {
	if filter.Page <= 0 {
		filter.Page = 1
	}
	if filter.PageSize <= 0 {
		filter.PageSize = 20
	}
	conds := []string{"TRUE"}
	var args []any
	if filter.CampaignID != nil {
		conds = append(conds, "m.campaign_id = ?")
		args = append(args, *filter.CampaignID)
	}
	if filter.CardID != nil {
		conds = append(conds, "m.card_id = ?")
		args = append(args, *filter.CardID)
	}
	if filter.MSISDN != "" {
		conds = append(conds, "(m.msisdn = ? OR m.card_id IN (SELECT id FROM cards WHERE msisdn = ?))")
		args = append(args, filter.MSISDN, filter.MSISDN)
	}
	if filter.Direction != "" {
		conds = append(conds, "m.direction = ?")
		args = append(args, filter.Direction)
	}
	if filter.Status != "" {
		conds = append(conds, "m.status = ?")
		args = append(args, filter.Status)
	}
	if !filter.From.IsZero() {
		conds = append(conds, "m.created_at >= ?")
		args = append(args, filter.From)
	}
	if !filter.To.IsZero() {
		conds = append(conds, "m.created_at <= ?")
		args = append(args, filter.To)
	}
	where := " WHERE " + strings.Join(conds, " AND ")

	var total int64
	if err := s.db.WithContext(ctx).Raw("SELECT count(*) FROM message_history m"+where, args...).Scan(&total).Error; err != nil {
		return nil, 0, fmt.Errorf("count messages: %w", err)
	}
	var rows []messageRow
	pageArgs := append(append([]any{}, args...), filter.PageSize, (filter.Page-1)*filter.PageSize)
	if err := s.db.WithContext(ctx).Raw(messageSelect+where+" ORDER BY m.created_at DESC, m.id DESC LIMIT ? OFFSET ?", pageArgs...).
		Scan(&rows).Error; err != nil {
		return nil, 0, fmt.Errorf("list messages: %w", err)
	}
	return records(rows), total, nil
}

// RecentActivity returns the most recent messages.
func (s *QueryStore) RecentActivity(ctx context.Context, limit int) ([]store.MessageRecord, error) {
	if limit <= 0 {
		limit = 50
	}
	var rows []messageRow
	if err := s.db.WithContext(ctx).Raw(messageSelect+" ORDER BY m.created_at DESC, m.id DESC LIMIT ?", limit).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("recent activity: %w", err)
	}
	return records(rows), nil
}

// MessageMetrics returns aggregate message counts since the given time.
func (s *QueryStore) MessageMetrics(ctx context.Context, since time.Time) (store.MessageMetrics, error) {
	var m store.MessageMetrics
	row := s.db.WithContext(ctx).Raw(`
		SELECT count(*),
		       count(*) FILTER (WHERE direction = 'MT'),
		       count(*) FILTER (WHERE direction = 'MO'),
		       count(*) FILTER (WHERE dlr_status = 'DELIVRD' OR status = 'delivered'),
		       count(*) FILTER (WHERE dlr_status IS NOT NULL AND dlr_status NOT IN ('', 'DELIVRD'))
		FROM message_history WHERE created_at >= ?`, since).Row()
	if err := row.Scan(&m.Total, &m.MT, &m.MO, &m.Delivered, &m.Undelivered); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.MessageMetrics{}, nil
		}
		return store.MessageMetrics{}, fmt.Errorf("message metrics: %w", err)
	}
	return m, nil
}

// CampaignThroughput returns hourly MT/delivered/failed counts of a campaign.
func (s *QueryStore) CampaignThroughput(ctx context.Context, campaignID uuid.UUID, since time.Time) ([]store.ThroughputPoint, error) {
	return s.throughput(ctx, since, &campaignID, "1 hour")
}

// MinuteThroughput returns per-minute average rates per second for the last hour.
func (s *QueryStore) MinuteThroughput(ctx context.Context) ([]store.ThroughputPoint, error) {
	points, err := s.throughput(ctx, time.Now().UTC().Add(-time.Hour), nil, "1 minute")
	if err != nil {
		return nil, err
	}
	for i := range points {
		points[i].Sent /= 60
		points[i].Delivered /= 60
		points[i].Failed /= 60
	}
	return points, nil
}

func (s *QueryStore) throughput(ctx context.Context, since time.Time, campaignID *uuid.UUID, bucket string) ([]store.ThroughputPoint, error) {
	q := `
		SELECT time_bucket(?::interval, created_at) AS bucket,
		       count(*) FILTER (WHERE direction = 'MT'),
		       count(*) FILTER (WHERE dlr_status = 'DELIVRD' OR status = 'delivered'),
		       count(*) FILTER (WHERE dlr_status IS NOT NULL AND dlr_status NOT IN ('', 'DELIVRD'))
		FROM message_history WHERE created_at >= ?`
	args := []any{bucket, since}
	if campaignID != nil {
		q += " AND campaign_id = ?"
		args = append(args, *campaignID)
	}
	q += " GROUP BY bucket ORDER BY bucket"
	rows, err := s.db.WithContext(ctx).Raw(q, args...).Rows()
	if err != nil {
		return nil, fmt.Errorf("throughput query: %w", err)
	}
	defer func() { _ = rows.Close() }()
	points := []store.ThroughputPoint{}
	for rows.Next() {
		var p store.ThroughputPoint
		if err := rows.Scan(&p.Timestamp, &p.Sent, &p.Delivered, &p.Failed); err != nil {
			return nil, fmt.Errorf("scan throughput row: %w", err)
		}
		points = append(points, p)
	}
	return points, rows.Err()
}

// ErrorSummary groups message errors since the given time (optionally of one
// campaign) and lists the campaigns with the most failed cards.
func (s *QueryStore) ErrorSummary(ctx context.Context, since time.Time, campaignID *uuid.UUID) (store.ErrorSummary, error) {
	where := "created_at >= ?"
	args := []any{since}
	if campaignID != nil {
		where += " AND campaign_id = ?"
		args = append(args, *campaignID)
	}
	var out store.ErrorSummary
	var err error
	if out.StatusErrors, err = s.errorCounts(ctx,
		"COALESCE(NULLIF(error_code, ''), status)", where+" AND status = 'failed'", args); err != nil {
		return out, fmt.Errorf("status error summary: %w", err)
	}
	if out.DLRErrors, err = s.errorCounts(ctx,
		"dlr_status", where+" AND dlr_status IS NOT NULL AND dlr_status NOT IN ('', 'DELIVRD')", args); err != nil {
		return out, fmt.Errorf("DLR error summary: %w", err)
	}
	if out.PoRErrors, err = s.errorCounts(ctx,
		"COALESCE(por->>'status_text', por->>'status_code')",
		where+" AND por IS NOT NULL AND COALESCE((por->>'status_code')::int, 0) <> 0", args); err != nil {
		return out, fmt.Errorf("PoR error summary: %w", err)
	}

	cq := `
		SELECT s.campaign_id, c.name AS campaign_name, s.failed AS failed_count
		FROM campaign_stats s JOIN campaigns c ON c.id = s.campaign_id
		WHERE s.failed > 0`
	var cargs []any
	if campaignID != nil {
		cq += " AND s.campaign_id = ?"
		cargs = append(cargs, *campaignID)
	}
	cq += " ORDER BY s.failed DESC, c.name LIMIT 20"
	out.CampaignErrors = []store.CampaignErrorCount{}
	if err := s.db.WithContext(ctx).Raw(cq, cargs...).Scan(&out.CampaignErrors).Error; err != nil {
		return out, fmt.Errorf("campaign error summary: %w", err)
	}
	return out, nil
}

func (s *QueryStore) errorCounts(ctx context.Context, keyExpr, where string, args []any) ([]store.ErrorCount, error) {
	out := []store.ErrorCount{}
	q := fmt.Sprintf(`SELECT %s AS key, count(*) AS count FROM message_history WHERE %s GROUP BY 1 ORDER BY 2 DESC, 1 LIMIT 50`, keyExpr, where)
	if err := s.db.WithContext(ctx).Raw(q, args...).Scan(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}
