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

	"ota-platform/internal/controlplane"
	"ota-platform/internal/db"
	"ota-platform/internal/msgid"
	"ota-platform/internal/pipeline"
	"ota-platform/internal/store"
)

// QueryStore implements controlplane.QueryStore backed by Postgres/TimescaleDB.
//
// card_states is append-only: the latest row per (campaign, card) is the
// card's state (function campaign_cards). Both card_states and
// message_events are hypertables: every query on them has a lower bound for
// their time, or it would look in every chunk there is. Methods that take a
// tx run in the caller's transaction (nil = their own statement).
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

// CampaignStats adds up the campaign's totals (zero if the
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
	Total       int64      `gorm:"column:total"` // cards on all pages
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
	since, err := s.CampaignSince(ctx, filter.CampaignID)
	if err != nil {
		return nil, 0, err
	}
	// First the cards of the page, then the newest state of these only: a
	// campaign can have millions of cards. The campaign's totals include cards
	// deleted since; counting the others would read all of them.
	page := `SELECT c.id FROM campaign_targets t JOIN cards c ON c.id = t.card_id WHERE t.campaign_id = @campaign`
	total := `SELECT COALESCE((SELECT total FROM campaign_stats WHERE campaign_id = @campaign), 0)`
	with := ""
	if filter.Status != "" {
		with = `WITH m AS MATERIALIZED (
			SELECT s.card_id FROM card_states s
			WHERE s.campaign_id = @campaign AND s.updated_at >= @since AND s.status = @status AND NOT EXISTS (
				SELECT 1 FROM card_states n WHERE n.campaign_id = @campaign AND n.updated_at >= @since
				  AND n.card_group = s.card_group AND n.card_id = s.card_id AND n.transition_seq > s.transition_seq))`
		page = `SELECT c.id FROM m JOIN cards c ON c.id = m.card_id`
		total = `SELECT count(*) FROM m JOIN cards c ON c.id = m.card_id`
	}
	var rows []campaignCardRow
	if err := s.db.WithContext(ctx).Raw(with+`
		SELECT n.total, l.card_id, c.iccid, c.imsi, c.msisdn, l.status, l.current_step, l.retry_count,
		       l.last_msg_id, COALESCE(l.last_error, '') AS last_error, l.updated_at, l.por
		FROM (`+total+`) n(total)
		LEFT JOIN (`+page+` ORDER BY c.iccid LIMIT @limit OFFSET @offset) p ON n.total > 0
		LEFT JOIN cards c ON c.id = p.id
		LEFT JOIN LATERAL (
			SELECT s.* FROM card_states s
			WHERE s.campaign_id = @campaign AND s.updated_at >= @since AND s.card_group = card_group(p.id) AND s.card_id = p.id
			ORDER BY s.transition_seq DESC, s.updated_at DESC LIMIT 1) l ON true
		ORDER BY c.iccid`,
		sql.Named("campaign", filter.CampaignID), sql.Named("since", since), sql.Named("status", filter.Status),
		sql.Named("limit", filter.PageSize), sql.Named("offset", (filter.Page-1)*filter.PageSize)).Scan(&rows).Error; err != nil {
		return nil, 0, fmt.Errorf("list campaign cards: %w", err)
	}
	cards := rows[0].Total
	if rows[0].CardID == uuid.Nil { // a page without cards
		rows = nil
	}
	// A state without a PoR shows the one of the card's last message, if any.
	var msgs []uuid.UUID
	for _, r := range rows {
		if len(r.PoR) == 0 && r.LastMsgID != nil {
			msgs = append(msgs, *r.LastMsgID)
		}
	}
	pors, err := s.MessagePoRs(ctx, msgs)
	if err != nil {
		return nil, 0, err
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
		} else if r.LastMsgID != nil {
			v.PoR = pors[*r.LastMsgID]
		}
		out = append(out, v)
	}
	return out, cards, nil
}

// InitializeCampaign writes the first state (pending, transition_seq 0, at
// step) of every target card and the campaign's totals, and returns the number
// of cards. at is the campaign's start.
func (s *QueryStore) InitializeCampaign(ctx context.Context, tx *gorm.DB, campaignID uuid.UUID, step int, at time.Time) (int64, error) {
	conn := s.conn(ctx, tx)
	res := conn.Exec(`
		INSERT INTO card_states (campaign_id, card_group, card_id, transition_seq, updated_at, status, current_step)
		SELECT campaign_id, card_group(card_id), card_id, 0, ?::timestamptz, 'pending', ?::int
		FROM campaign_targets WHERE campaign_id = ?`, at, step, campaignID)
	if res.Error != nil {
		return 0, fmt.Errorf("insert initial card states: %w", res.Error)
	}
	if err := conn.Exec(`
		INSERT INTO campaign_totals (campaign_id, card_group, pending)
		SELECT campaign_id, card_group(card_id), count(*) FROM campaign_targets WHERE campaign_id = ? GROUP BY 1, 2`,
		campaignID).Error; err != nil {
		return 0, fmt.Errorf("insert campaign totals: %w", err)
	}
	return res.RowsAffected, nil
}

// lockTotals locks the campaign's totals, in the order the state writers do.
// Once it returns, every state stored before is visible to the next statement,
// and no writer adds one until the transaction ends.
func lockTotals(conn *gorm.DB, campaignID uuid.UUID) error {
	if err := conn.Exec(`SELECT 1 FROM campaign_totals WHERE campaign_id = ? ORDER BY card_group FOR UPDATE`, campaignID).Error; err != nil {
		return fmt.Errorf("lock campaign totals: %w", err)
	}
	return nil
}

// uuidArray is ids as a Postgres array literal.
func uuidArray(ids []uuid.UUID) string {
	var b strings.Builder
	b.WriteByte('{')
	for i, id := range ids {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(id.String())
	}
	b.WriteByte('}')
	return b.String()
}

// AbortCampaign appends a skipped row (last_error "aborted") for every card
// that is not in a final state, closes the campaign's totals, so that no state
// is added after it. It returns the number of skipped cards.
func (s *QueryStore) AbortCampaign(ctx context.Context, tx *gorm.DB, campaignID uuid.UUID, updatedAt time.Time) (int, error) {
	var skipped int
	err := s.conn(ctx, tx).Transaction(func(conn *gorm.DB) error {
		since, err := CampaignSince(ctx, conn, campaignID)
		if err != nil {
			return err
		}
		if err := lockTotals(conn, campaignID); err != nil {
			return err
		}
		res := conn.Exec(`
			INSERT INTO card_states
				(card_id, card_group, campaign_id, status, current_step, retry_count, last_msg_id, last_error, transition_seq, updated_at)
			SELECT card_id, card_group, campaign_id, 'skipped', current_step, retry_count, last_msg_id, 'aborted', transition_seq + 1, ?
			FROM campaign_cards(?, ?)
			WHERE status NOT IN ('completed', 'failed', 'unknown', 'skipped')`,
			updatedAt, campaignID, since)
		if res.Error != nil {
			return fmt.Errorf("skip card states: %w", res.Error)
		}
		skipped = int(res.RowsAffected)
		if err := conn.Exec(`UPDATE campaign_totals SET closed = true, skipped = skipped + pending + queued + in_progress,
			pending = 0, queued = 0, in_progress = 0 WHERE campaign_id = ?`, campaignID).Error; err != nil {
			return fmt.Errorf("close campaign totals: %w", err)
		}
		return nil
	})
	return skipped, err
}

// ResetFailedCards appends a pending row (retry_count 0, no error) at step
// for every card whose latest state is failed, and returns their IDs. A
// campaign that no longer has all its states gives a store.TotalsError.
func (s *QueryStore) ResetFailedCards(ctx context.Context, tx *gorm.DB, campaignID uuid.UUID, step int, updatedAt time.Time) ([]uuid.UUID, error) {
	var ids []uuid.UUID
	err := s.conn(ctx, tx).Transaction(func(conn *gorm.DB) error {
		since, err := CampaignSince(ctx, conn, campaignID)
		if err != nil {
			return err
		}
		if err := lockTotals(conn, campaignID); err != nil {
			return err
		}
		// The campaign ends again when all its states say so, which they cannot
		// if retention has dropped some.
		totals, err := NewQueryStore(conn).CampaignStats(ctx, campaignID)
		if err != nil {
			return err
		}
		states, err := CountCampaign(ctx, conn, campaignID)
		if err != nil {
			return err
		}
		if states != totals {
			return &store.TotalsError{Totals: totals, States: states}
		}
		if err := conn.Raw(`
			INSERT INTO card_states
				(card_id, card_group, campaign_id, status, current_step, retry_count, last_msg_id, last_error, transition_seq, updated_at)
			SELECT card_id, card_group, campaign_id, 'pending', ?, 0, NULL, '', transition_seq + 1, ?
			FROM campaign_cards(?, ?)
			WHERE status = 'failed'
			RETURNING card_id`, step, updatedAt, campaignID, since).Scan(&ids).Error; err != nil {
			return fmt.Errorf("reset failed cards: %w", err)
		}
		if err := conn.Exec(`UPDATE campaign_totals SET pending = pending + failed, failed = 0
			WHERE campaign_id = ? AND failed <> 0`, campaignID).Error; err != nil {
			return fmt.Errorf("move campaign totals: %w", err)
		}
		return nil
	})
	return ids, err
}

// CountCampaign counts the latest states of the campaign's cards: what
// CampaignStats has to show.
func CountCampaign(ctx context.Context, tx *gorm.DB, campaignID uuid.UUID) (store.CampaignStats, error) {
	since, err := CampaignSince(ctx, tx, campaignID)
	if err != nil {
		return store.CampaignStats{}, err
	}
	var row db.CampaignStatsRow
	err = tx.WithContext(ctx).Raw(`
		SELECT count(*) AS total,
		       count(*) FILTER (WHERE status = 'pending')   AS pending,
		       count(*) FILTER (WHERE status = 'queued')    AS queued,
		       count(*) FILTER (WHERE status IN ('awaiting_dlr', 'awaiting_por', 'awaiting_session', 'in_session')) AS in_progress,
		       count(*) FILTER (WHERE status = 'completed') AS completed,
		       count(*) FILTER (WHERE status = 'failed')    AS failed,
		       count(*) FILTER (WHERE status = 'skipped')   AS skipped,
		       count(*) FILTER (WHERE status = 'unknown')   AS unknown
		FROM campaign_cards(?, ?)`, campaignID, since).Scan(&row).Error
	if err != nil {
		return store.CampaignStats{}, fmt.Errorf("count card states: %w", err)
	}
	return statsFromRow(row), nil
}

// GetCardState reads the latest execution state of a card in any campaign.
func (s *QueryStore) GetCardState(ctx context.Context, cardID uuid.UUID) (*store.CardStateRecord, error) {
	var since []time.Time
	if err := s.db.WithContext(ctx).Raw(`SELECT COALESCE(c.started_at, c.created_at)
		FROM campaign_targets t JOIN campaigns c ON c.id = t.campaign_id
		WHERE t.card_id = ? AND c.card_results_deleted_at IS NULL ORDER BY 1 DESC`, cardID).Scan(&since).Error; err != nil {
		return nil, fmt.Errorf("campaigns of the card: %w", err)
	}
	// The newest campaign usually has it; an older one can still run.
	var newest *store.CardStateRecord
	for _, start := range since {
		if newest != nil && newest.UpdatedAt.After(start) {
			break
		}
		start = start.Add(-clockSlack)
		var rows []store.CardStateRecord
		if err := s.db.WithContext(ctx).Raw(`
			SELECT l.card_id, l.campaign_id, l.status, l.current_step, l.retry_count, l.last_msg_id,
			       l.last_error AS last_error_text, l.updated_at
			FROM campaign_targets t CROSS JOIN LATERAL campaign_cards(t.campaign_id, ?) l
			WHERE t.card_id = ? AND l.card_group = card_group(?) AND l.card_id = ?
			  AND NOT EXISTS (SELECT 1 FROM campaigns c WHERE c.id = t.campaign_id AND c.card_results_deleted_at IS NOT NULL)
			ORDER BY l.updated_at DESC LIMIT 1`, start, cardID, cardID, cardID).Scan(&rows).Error; err != nil {
			return nil, fmt.Errorf("get card state: %w", err)
		}
		if len(rows) > 0 {
			newest = &rows[0]
		}
	}
	return newest, nil
}

// UnfinishedSince is the lower bound for the times of the states of every
// campaign that runs or is paused.
func (s *QueryStore) UnfinishedSince(ctx context.Context) (time.Time, error) {
	return unfinishedSince(ctx, s.db)
}

// CampaignSince is the lower bound for the times of a campaign's states.
func (s *QueryStore) CampaignSince(ctx context.Context, campaign uuid.UUID) (time.Time, error) {
	return CampaignSince(ctx, s.db, campaign)
}

// ---------- Message queries (message_events hypertable) ----------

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
	SentAt         time.Time  `gorm:"column:sent_at"`
	UpdatedAt      time.Time  `gorm:"column:updated_at"`
}

const messageSelect = `
	SELECT m.id, m.campaign_id, m.card_id, COALESCE(m.msisdn, c.msisdn, '') AS msisdn,
	       COALESCE(c.iccid, '') AS iccid, m.direction, m.status, m.smpp_message_id, m.dlr_status, m.counter_hex,
	       m.raw_payload, m.secured_payload, m.deliver_report, m.error_code, m.mt_id, m.mo_id, m.transport,
	       m.serving_node, m.por, m.sent_at, m.updated_at
	FROM messages m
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
		CreatedAt:      r.SentAt,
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
	if err := s.db.WithContext(ctx).Raw(messageSelect+" WHERE m.id = ? AND m.sent_at = ?", msgID, msgid.Time(msgID)).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("get message: %w", err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	rec := rows[0].record()
	return &rec, nil
}

// MessagePoRs returns the PoR of each of the messages that has one.
func (s *QueryStore) MessagePoRs(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]json.RawMessage, error) {
	out := map[uuid.UUID]json.RawMessage{}
	if len(ids) == 0 {
		return out, nil
	}
	first, last := msgid.Time(ids[0]), msgid.Time(ids[0])
	for _, id := range ids {
		if t := msgid.Time(id); t.Before(first) {
			first = t
		} else if t.After(last) {
			last = t
		}
	}
	var rows []struct {
		ID  uuid.UUID `gorm:"column:message_id"`
		PoR []byte    `gorm:"column:por"`
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT message_id, por FROM message_events
		WHERE message_id = ANY(?::uuid[]) AND sent_at BETWEEN ? AND ? AND event = ? AND por IS NOT NULL`,
		uuidArray(ids), first, last, pipeline.EventAnswer).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("PoRs of messages: %w", err)
	}
	for _, r := range rows {
		out[r.ID] = r.PoR
	}
	return out, nil
}

// unfilteredMessageDays is how far back a message list goes that names no
// campaign, no card and no start time.
const unfilteredMessageDays = 30

// messagesSince is the lower bound of a message list: the start time asked
// for, else what the campaign or the card was made at (they have no older
// messages), else unfilteredMessageDays.
func (s *QueryStore) messagesSince(ctx context.Context, filter store.MessageFilter) (time.Time, error) {
	if !filter.From.IsZero() {
		return filter.From, nil
	}
	table, id := "campaigns", filter.CampaignID
	if id == nil {
		table, id = "cards", filter.CardID
	}
	var since []time.Time
	if id != nil {
		if err := s.db.WithContext(ctx).Raw("SELECT created_at - INTERVAL '1 hour' FROM "+table+" WHERE id = ?", *id).Scan(&since).Error; err != nil {
			return time.Time{}, fmt.Errorf("start of the messages: %w", err)
		}
	}
	if len(since) == 0 {
		return time.Now().AddDate(0, 0, -unfilteredMessageDays), nil
	}
	return since[0], nil
}

// ListMessages returns one page of messages matching the filter, newest first.
func (s *QueryStore) ListMessages(ctx context.Context, filter store.MessageFilter) ([]store.MessageRecord, int64, error) {
	if filter.Page <= 0 {
		filter.Page = 1
	}
	if filter.PageSize <= 0 {
		filter.PageSize = 20
	}
	since, err := s.messagesSince(ctx, filter)
	if err != nil {
		return nil, 0, err
	}
	conds := []string{"m.sent_at >= ?"}
	args := []any{since}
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
	if !filter.To.IsZero() {
		conds = append(conds, "m.sent_at <= ?")
		args = append(args, filter.To)
	}
	count := "SELECT count(*) FROM (SELECT * FROM message_events WHERE event = 0) m"
	if filter.Status != "" {
		count = "SELECT count(*) FROM messages m" // the status takes all events
		conds = append(conds, "m.status = ?")
		args = append(args, filter.Status)
	}
	where := " WHERE " + strings.Join(conds, " AND ")

	var total int64
	if err := s.db.WithContext(ctx).Raw(count+where, args...).Scan(&total).Error; err != nil {
		return nil, 0, fmt.Errorf("count messages: %w", err)
	}
	var rows []messageRow
	args = append(args, filter.PageSize, (filter.Page-1)*filter.PageSize)
	if err := s.db.WithContext(ctx).Raw(messageSelect+where+" ORDER BY m.sent_at DESC, m.id DESC LIMIT ? OFFSET ?", args...).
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
	if err := s.db.WithContext(ctx).Raw(messageSelect+" WHERE m.sent_at >= ? ORDER BY m.sent_at DESC, m.id DESC LIMIT ?",
		time.Now().AddDate(0, 0, -unfilteredMessageDays), limit).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("recent activity: %w", err)
	}
	return records(rows), nil
}

// outcome gives one row per message that has a receipt, with its last one: an
// SMSC can repeat a receipt or correct it. The condition on the messages and
// GROUP BY message_id follow.
const outcome = `SELECT min(sent_at) AS sent_at, NULL AS direction, last(dlr_status, event_at) AS dlr_status
	FROM message_events WHERE event <> 2 AND dlr_status IS NOT NULL AND `

// outcomeCounts counts delivered, undelivered and unknown messages. Its two
// arguments are pipeline.NotDeliveredStatuses.
const outcomeCounts = `count(*) FILTER (WHERE dlr_status = 'DELIVRD'),
		       count(*) FILTER (WHERE dlr_status IN ?),
		       count(*) FILTER (WHERE dlr_status <> 'DELIVRD' AND dlr_status NOT IN ?)`

// sentAndOutcome gives one row for each message and one for each outcome. The
// arguments of where are needed twice.
func sentAndOutcome(where string) string {
	return `SELECT sent_at, direction, NULL AS dlr_status FROM message_events WHERE event = 0 AND ` + where +
		` UNION ALL ` + outcome + where + ` GROUP BY message_id`
}

// MessageMetrics returns aggregate message counts since the given time.
func (s *QueryStore) MessageMetrics(ctx context.Context, since time.Time) (store.MessageMetrics, error) {
	var m store.MessageMetrics
	row := s.db.WithContext(ctx).Raw(`
		SELECT count(direction),
		       count(*) FILTER (WHERE direction = 'MT'),
		       count(*) FILTER (WHERE direction = 'MO'),
		       `+outcomeCounts+`
		FROM (`+sentAndOutcome("sent_at >= ?")+`) m`, pipeline.NotDeliveredStatuses, pipeline.NotDeliveredStatuses, since, since).Row()
	if err := row.Scan(&m.Total, &m.MT, &m.MO, &m.Delivered, &m.Undelivered, &m.Unknown); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.MessageMetrics{}, nil
		}
		return store.MessageMetrics{}, fmt.Errorf("message metrics: %w", err)
	}
	return m, nil
}

// CampaignThroughput returns hourly MT, delivered, failed and unknown counts of a campaign.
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
		points[i].Unknown /= 60
	}
	return points, nil
}

func (s *QueryStore) throughput(ctx context.Context, since time.Time, campaignID *uuid.UUID, bucket string) ([]store.ThroughputPoint, error) {
	q := `
		SELECT time_bucket(?::interval, sent_at) AS bucket,
		       count(*) FILTER (WHERE direction = 'MT'),
		       ` + outcomeCounts + `
		FROM (`
	where, args := "sent_at >= ?", []any{since}
	if campaignID != nil {
		where += " AND campaign_id = ?"
		args = append(args, *campaignID)
	}
	q += sentAndOutcome(where) + ") m GROUP BY bucket ORDER BY bucket"
	all := append([]any{bucket, pipeline.NotDeliveredStatuses, pipeline.NotDeliveredStatuses}, args...)
	rows, err := s.db.WithContext(ctx).Raw(q, append(all, args...)...).Rows()
	if err != nil {
		return nil, fmt.Errorf("throughput query: %w", err)
	}
	defer func() { _ = rows.Close() }()
	points := []store.ThroughputPoint{}
	for rows.Next() {
		var p store.ThroughputPoint
		if err := rows.Scan(&p.Timestamp, &p.Sent, &p.Delivered, &p.Failed, &p.Unknown); err != nil {
			return nil, fmt.Errorf("scan throughput row: %w", err)
		}
		points = append(points, p)
	}
	return points, rows.Err()
}

// ErrorSummary groups message errors since the given time (optionally of one
// campaign) and lists the campaigns with the most failed cards.
func (s *QueryStore) ErrorSummary(ctx context.Context, since time.Time, campaignID *uuid.UUID) (store.ErrorSummary, error) {
	where := "sent_at >= ?"
	args := []any{since}
	if campaignID != nil {
		where += " AND campaign_id = ?"
		args = append(args, *campaignID)
	}
	var out store.ErrorSummary
	var err error
	// A message that failed and did better later (an answer after the timeout)
	// has a later event with another status.
	if out.StatusErrors, err = s.errorCounts(ctx, `
		SELECT COALESCE(NULLIF(error_code, ''), status) AS key FROM (
			SELECT last(status, event_at) FILTER (WHERE status IS NOT NULL) AS status,
			       last(error_code, event_at) FILTER (WHERE error_code IS NOT NULL) AS error_code
			FROM message_events WHERE event <> 2 AND message_id IN (
				SELECT message_id FROM message_events WHERE `+where+` AND status = 'failed')
				AND sent_at >= ? GROUP BY message_id) m
		WHERE status = 'failed'`, append(append([]any{}, args...), since)); err != nil {
		return out, fmt.Errorf("status error summary: %w", err)
	}
	if out.DLRErrors, err = s.errorCounts(ctx,
		"SELECT dlr_status AS key FROM ("+outcome+where+" GROUP BY message_id) m WHERE dlr_status <> 'DELIVRD'", args); err != nil {
		return out, fmt.Errorf("DLR error summary: %w", err)
	}
	if out.PoRErrors, err = s.errorCounts(ctx, `
		SELECT COALESCE(por->>'status_text', por->>'status_code') AS key FROM message_events
		WHERE `+where+" AND por IS NOT NULL AND COALESCE((por->>'status_code')::int, 0) <> 0", args); err != nil {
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

// errorCounts counts the keys that query returns.
func (s *QueryStore) errorCounts(ctx context.Context, query string, args []any) ([]store.ErrorCount, error) {
	out := []store.ErrorCount{}
	if err := s.db.WithContext(ctx).Raw("SELECT key, count(*) AS count FROM ("+query+") q GROUP BY 1 ORDER BY 2 DESC, 1 LIMIT 50", args...).
		Scan(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// With returns the store on tx.
func (s *QueryStore) With(tx *gorm.DB) controlplane.QueryStore { return NewQueryStore(tx) }
