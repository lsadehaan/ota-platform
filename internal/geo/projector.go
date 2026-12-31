package geo

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"
)

// projectorLock is the advisory lock that keeps a second engine on the same
// database from projecting the same queue rows at the same time.
const projectorLock = 74_209

// ProjectBatch is the most queue rows one projector step takes.
const ProjectBatch = 20000

// Projector keeps campaign_card_geo and the running totals of real campaigns
// up to date. Triggers put every card whose state (card_states) or
// serving switch (message_events.serving_node) changed into
// campaign_geo_queue, in the same transaction as the change; the projector
// takes the queue in batches and, in one transaction per batch, reads each
// card's newest state, works out its outcome and position, stores them and
// adds the differences to the totals. A crash leaves the queue rows in place,
// so nothing is lost or counted twice.
type Projector struct {
	db       *sql.DB
	switches func() *SwitchTable
	logger   *zap.Logger
}

// NewProjector creates the projector. switches returns the current switch table.
func NewProjector(db *sql.DB, switches func() *SwitchTable, logger *zap.Logger) *Projector {
	return &Projector{db: db, switches: switches, logger: logger}
}

// Run projects until ctx ends: at once again after a full batch, otherwise
// once a second.
func (p *Projector) Run(ctx context.Context) {
	for {
		n, err := p.Step(ctx)
		if err != nil && ctx.Err() == nil {
			p.logger.Warn("campaign globe projection failed", zap.Error(err))
		}
		if n >= ProjectBatch && err == nil {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

// Step projects one batch and returns the number of queue rows it took.
func (p *Projector) Step(ctx context.Context) (int, error) {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	var locked bool
	if err := tx.QueryRowContext(ctx, "SELECT pg_try_advisory_xact_lock($1)", projectorLock).Scan(&locked); err != nil || !locked {
		return 0, err
	}
	rows, err := tx.QueryContext(ctx, `DELETE FROM campaign_geo_queue
		WHERE ctid = ANY(ARRAY(SELECT ctid FROM campaign_geo_queue LIMIT $1))
		RETURNING campaign_id::text, card_id::text`, ProjectBatch)
	if err != nil {
		return 0, fmt.Errorf("take queue: %w", err)
	}
	byCampaign := map[string]map[string]bool{}
	n := 0
	for rows.Next() {
		var campaign, card string
		if err := rows.Scan(&campaign, &card); err != nil {
			_ = rows.Close()
			return 0, err
		}
		n++
		if byCampaign[campaign] == nil {
			byCampaign[campaign] = map[string]bool{}
		}
		byCampaign[campaign][card] = true
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if n == 0 {
		return 0, nil
	}
	switches := p.switches()
	for campaign, set := range byCampaign {
		cards := make([]string, 0, len(set))
		for c := range set {
			cards = append(cards, c)
		}
		if err := p.project(ctx, tx, campaign, cards, switches); err != nil {
			return 0, fmt.Errorf("campaign %s: %w", campaign, err)
		}
	}
	return n, tx.Commit()
}

// geoRow is one row of campaign_card_geo.
type geoRow struct {
	seq         int64
	outcome     Outcome
	switchGT    string
	switchSeen  time.Time
	radioCell   string
	radioSeen   time.Time
	locatedBy   Located
	cell        int64
	region      string
	cardType    string
	cardExists  bool // the card is in cards (for card_locations)
	newSighting bool // a newer serving switch or radio cell than stored
}

// same reports whether two rows store the same values.
func (r *geoRow) same(o *geoRow) bool {
	return r.seq == o.seq && r.outcome == o.outcome && r.switchGT == o.switchGT && r.switchSeen.Equal(o.switchSeen) &&
		r.radioCell == o.radioCell && r.radioSeen.Equal(o.radioSeen) && r.locatedBy == o.locatedBy &&
		r.cell == o.cell && r.region == o.region && r.cardType == o.cardType
}

// $1 campaign, $2 cards, $3 a time before which the campaign has no rows.
const (
	// newestStates is the newest state of each card.
	newestStates = `SELECT u.card_id::text, s.status, COALESCE(s.last_error, ''), s.por, s.transition_seq, s.updated_at
		FROM unnest($2::uuid[]) AS u(card_id)
		CROSS JOIN LATERAL (
			SELECT status, last_error, por, transition_seq, updated_at FROM card_states s
			WHERE s.campaign_id = $1 AND s.card_group = card_group(u.card_id) AND s.card_id = u.card_id AND s.updated_at >= $3
			ORDER BY transition_seq DESC, updated_at DESC LIMIT 1) s`

	// newestSwitches is the newest serving switch that the SMSC reported for an
	// MT of the campaign. campaign_id is compared as text so that a cached
	// generic plan cannot pick the campaign index and scan the whole campaign
	// once per card.
	newestSwitches = `SELECT u.card_id::text, m.serving_node, m.event_at
		FROM unnest($2::uuid[]) AS u(card_id)
		CROSS JOIN LATERAL (
			SELECT e.serving_node, e.event_at
			FROM message_events b JOIN message_events e ON e.message_id = b.message_id AND e.sent_at = b.sent_at
			WHERE b.event = 0 AND b.card_id = u.card_id AND b.campaign_id::text = $1 AND e.serving_node IS NOT NULL
			  AND b.sent_at >= $3 AND e.sent_at >= $3
			ORDER BY b.sent_at DESC, e.event_at DESC LIMIT 1) m`
)

func (p *Projector) project(ctx context.Context, tx *sql.Tx, campaign string, cards []string, switches *SwitchTable) error {
	cur := make(map[string]*geoRow, len(cards))

	// Stored rows.
	rows, err := tx.QueryContext(ctx, `SELECT card_id::text, transition_seq, outcome, switch_gt, switch_seen_at,
			radio_cell, radio_seen_at, located_by, COALESCE(cell, 0), region, card_type
		FROM campaign_card_geo WHERE campaign_id = $1 AND card_id = ANY($2::uuid[])`, campaign, cards)
	if err != nil {
		return fmt.Errorf("stored rows: %w", err)
	}
	for rows.Next() {
		r := &geoRow{}
		var id string
		var sw, rd sql.NullTime
		if err := rows.Scan(&id, &r.seq, &r.outcome, &r.switchGT, &sw, &r.radioCell, &rd, &r.locatedBy, &r.cell, &r.region, &r.cardType); err != nil {
			_ = rows.Close()
			return err
		}
		r.switchSeen, r.radioSeen = sw.Time, rd.Time
		cur[id] = r
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	// New cards: card type and the last location from earlier campaigns.
	var fresh []string
	for _, c := range cards {
		if cur[c] == nil {
			fresh = append(fresh, c)
		}
	}
	base := map[string]*geoRow{}
	if len(fresh) > 0 {
		rows, err := tx.QueryContext(ctx, `SELECT c.id::text, COALESCE(p.name, ''), COALESCE(l.switch_gt, ''), l.switch_seen_at,
				COALESCE(l.radio_cell, ''), l.radio_seen_at
			FROM cards c LEFT JOIN profiles p ON p.id = c.profile_id LEFT JOIN card_locations l ON l.card_id = c.id
			WHERE c.id = ANY($1::uuid[])`, fresh)
		if err != nil {
			return fmt.Errorf("card types: %w", err)
		}
		for rows.Next() {
			r := &geoRow{cardExists: true}
			var id string
			var sw, rd sql.NullTime
			if err := rows.Scan(&id, &r.cardType, &r.switchGT, &sw, &r.radioCell, &rd); err != nil {
				_ = rows.Close()
				return err
			}
			r.switchSeen, r.radioSeen = sw.Time, rd.Time
			base[id] = r
		}
		_ = rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}

	// Nothing of the campaign is older than this (its start; clocks differ).
	var since time.Time
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(started_at, created_at) - INTERVAL '1 hour' FROM campaigns WHERE id = $1`,
		campaign).Scan(&since); errors.Is(err, sql.ErrNoRows) {
		return nil // deleted
	} else if err != nil {
		return fmt.Errorf("start of the campaign: %w", err)
	}

	// Newest state of each card.
	type state struct {
		status, lastError string
		por               []byte
		seq               int64
		at                time.Time
	}
	states := make(map[string]state, len(cards))
	rows, err = tx.QueryContext(ctx, newestStates, campaign, cards, since)
	if err != nil {
		return fmt.Errorf("states: %w", err)
	}
	for rows.Next() {
		var id string
		var st state
		if err := rows.Scan(&id, &st.status, &st.lastError, &st.por, &st.seq, &st.at); err != nil {
			_ = rows.Close()
			return err
		}
		states[id] = st
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	// Newest serving switch the SMSC reported for an MT of this campaign.
	type sighting struct {
		gt string
		at time.Time
	}
	serving := map[string]sighting{}
	rows, err = tx.QueryContext(ctx, newestSwitches, campaign, cards, since)
	if err != nil {
		return fmt.Errorf("serving switches: %w", err)
	}
	for rows.Next() {
		var id string
		var s sighting
		if err := rows.Scan(&id, &s.gt, &s.at); err != nil {
			_ = rows.Close()
			return err
		}
		if gt := NormalizeGT(s.gt); gt != "" {
			s.gt = gt
			serving[id] = s
		}
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	// Work out the new rows.
	next := make(map[string]*geoRow, len(cards))
	var radioNeeded []RadioCell
	for _, id := range cards {
		old := cur[id]
		r := &geoRow{}
		switch {
		case old != nil:
			*r = *old
		case base[id] != nil:
			*r = *base[id]
		}
		r.cardExists = base[id] != nil || old != nil
		st, ok := states[id]
		if !ok && old == nil {
			continue // no state: nothing to count
		}
		if ok && st.seq >= r.seq {
			r.seq = st.seq
			r.outcome = Classify(st.status, st.lastError, st.por)
			if data := porResponseData(st.por); data != "" {
				if b, err := hex.DecodeString(data); err == nil {
					if rc, ok := ParseLocationInfo(b); ok && !st.at.Before(r.radioSeen) {
						if r.radioCell != rc.Label() || !r.radioSeen.Equal(st.at) {
							r.radioCell, r.radioSeen, r.newSighting = rc.Label(), st.at, true
						}
					}
				}
			}
		}
		if s, ok := serving[id]; ok && !s.at.Before(r.switchSeen) && (s.gt != r.switchGT || !s.at.Equal(r.switchSeen)) {
			r.switchGT, r.switchSeen, r.newSighting = s.gt, s.at, true
		}
		if rc, ok := parseRadioLabel(r.radioCell); ok {
			radioNeeded = append(radioNeeded, rc)
		}
		next[id] = r
	}
	radio, err := lookupRadioCells(ctx, tx, radioNeeded)
	if err != nil {
		return err
	}

	deltas := NewDeltas()
	var changed []string
	var sighted []string
	for id, r := range next {
		old := cur[id]
		r.locatedBy, r.cell, r.region = LocatedNone, 0, ""
		sw, swOK := Switch{}, false
		if r.switchGT != "" {
			sw, swOK = switches.Lookup(r.switchGT)
		}
		rc, rcOK := radio[r.radioCell]
		// The radio cell is the finer position; it wins unless the switch was
		// seen clearly later (the SIM moved since).
		useCell := rcOK && (!swOK || !r.radioSeen.Before(r.switchSeen.Add(-6*time.Hour)))
		switch {
		case useCell:
			r.locatedBy, r.cell = LocatedCell, LeafCell(rc.lat, rc.lon)
		case swOK:
			r.locatedBy, r.cell = LocatedSwitch, LeafCell(sw.Lat, sw.Lon)
		}
		switch {
		case swOK:
			r.region = sw.Region
		case rcOK:
			r.region = rc.region
		}
		if old != nil && old.same(r) {
			continue
		}
		if old != nil {
			deltas.Move(old.cell, old.region, old.outcome, r.cell, r.region, r.outcome)
		} else {
			deltas.Add(r.cell, r.region, r.outcome, +1)
		}
		changed = append(changed, id)
		if r.newSighting && r.cardExists {
			sighted = append(sighted, id)
		}
	}
	if len(changed) == 0 {
		return nil
	}
	if err := upsertGeoRows(ctx, tx, campaign, changed, next); err != nil {
		return err
	}
	if err := upsertCardLocations(ctx, tx, sighted, next); err != nil {
		return err
	}
	_, err = deltas.Apply(ctx, tx, Real, campaign)
	return err
}

func upsertGeoRows(ctx context.Context, tx *sql.Tx, campaign string, ids []string, rows map[string]*geoRow) error {
	n := len(ids)
	seq, outcome, locatedBy := make([]int64, n), make([]int16, n), make([]int16, n)
	switchGT, radioCell, region, cardType := make([]string, n), make([]string, n), make([]string, n), make([]string, n)
	switchSeen, radioSeen := make([]string, n), make([]string, n)
	cells := make([]int64, n)
	for i, id := range ids {
		r := rows[id]
		seq[i], outcome[i], locatedBy[i] = r.seq, int16(r.outcome), int16(r.locatedBy)
		switchGT[i], radioCell[i], region[i], cardType[i] = r.switchGT, r.radioCell, r.region, r.cardType
		switchSeen[i], radioSeen[i] = timeText(r.switchSeen), timeText(r.radioSeen)
		cells[i] = r.cell
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO campaign_card_geo AS g (campaign_id, card_id, transition_seq, outcome,
			switch_gt, switch_seen_at, radio_cell, radio_seen_at, located_by, cell, region, card_type, updated_at)
		SELECT $1::uuid, u.id, u.seq, u.outcome, u.sw, NULLIF(u.sws, '')::timestamptz, u.rc, NULLIF(u.rcs, '')::timestamptz,
			u.lb, NULLIF(u.cell, 0), u.region, u.ct, now()
		FROM unnest($2::uuid[], $3::bigint[], $4::smallint[], $5::text[], $6::text[], $7::text[], $8::text[],
			$9::smallint[], $10::bigint[], $11::text[], $12::text[])
			AS u(id, seq, outcome, sw, sws, rc, rcs, lb, cell, region, ct)
		ON CONFLICT (campaign_id, card_id) DO UPDATE SET transition_seq = EXCLUDED.transition_seq,
			outcome = EXCLUDED.outcome, switch_gt = EXCLUDED.switch_gt, switch_seen_at = EXCLUDED.switch_seen_at,
			radio_cell = EXCLUDED.radio_cell, radio_seen_at = EXCLUDED.radio_seen_at, located_by = EXCLUDED.located_by,
			cell = EXCLUDED.cell, region = EXCLUDED.region, card_type = EXCLUDED.card_type, updated_at = now()`,
		campaign, ids, seq, outcome, switchGT, switchSeen, radioCell, radioSeen, locatedBy, cells, region, cardType)
	if err != nil {
		return fmt.Errorf("store SIM rows: %w", err)
	}
	return nil
}

// upsertCardLocations keeps the newest sightings per SIM over all campaigns.
func upsertCardLocations(ctx context.Context, tx *sql.Tx, ids []string, rows map[string]*geoRow) error {
	if len(ids) == 0 {
		return nil
	}
	n := len(ids)
	sw, sws, rc, rcs := make([]string, n), make([]string, n), make([]string, n), make([]string, n)
	for i, id := range ids {
		r := rows[id]
		sw[i], sws[i], rc[i], rcs[i] = r.switchGT, timeText(r.switchSeen), r.radioCell, timeText(r.radioSeen)
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO card_locations AS l (card_id, switch_gt, switch_seen_at, radio_cell, radio_seen_at)
		SELECT u.id, u.sw, NULLIF(u.sws, '')::timestamptz, u.rc, NULLIF(u.rcs, '')::timestamptz
		FROM unnest($1::uuid[], $2::text[], $3::text[], $4::text[], $5::text[]) AS u(id, sw, sws, rc, rcs)
		WHERE EXISTS (SELECT 1 FROM cards c WHERE c.id = u.id)
		ON CONFLICT (card_id) DO UPDATE SET
			switch_gt      = CASE WHEN EXCLUDED.switch_seen_at > l.switch_seen_at OR l.switch_seen_at IS NULL THEN EXCLUDED.switch_gt ELSE l.switch_gt END,
			switch_seen_at = GREATEST(l.switch_seen_at, EXCLUDED.switch_seen_at),
			radio_cell     = CASE WHEN EXCLUDED.radio_seen_at > l.radio_seen_at OR l.radio_seen_at IS NULL THEN EXCLUDED.radio_cell ELSE l.radio_cell END,
			radio_seen_at  = GREATEST(l.radio_seen_at, EXCLUDED.radio_seen_at)`,
		ids, sw, sws, rc, rcs)
	if err != nil {
		return fmt.Errorf("store last locations: %w", err)
	}
	return nil
}

func timeText(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// parseRadioLabel reads "mcc-mnc-area-cell".
func parseRadioLabel(s string) (RadioCell, bool) {
	parts := strings.Split(s, "-")
	if len(parts) != 4 {
		return RadioCell{}, false
	}
	var v [4]int64
	for i, p := range parts {
		n, err := strconv.ParseInt(p, 10, 64)
		if err != nil || n < 0 {
			return RadioCell{}, false
		}
		v[i] = n
	}
	return RadioCell{MCC: int(v[0]), MNC: int(v[1]), Area: int(v[2]), Cell: v[3]}, true
}

type radioPos struct {
	lat, lon float64
	region   string
}

// lookupRadioCells finds cells in location_cells, by label.
func lookupRadioCells(ctx context.Context, tx *sql.Tx, cells []RadioCell) (map[string]radioPos, error) {
	out := map[string]radioPos{}
	if len(cells) == 0 {
		return out, nil
	}
	n := len(cells)
	mcc, mnc, area, cell := make([]int16, 0, n), make([]int16, 0, n), make([]int32, 0, n), make([]int64, 0, n)
	seen := map[string]bool{}
	for _, c := range cells {
		if seen[c.Label()] || c.MCC > 999 || c.MNC > 999 || c.Area > 1<<31-1 {
			continue
		}
		seen[c.Label()] = true
		mcc, mnc, area, cell = append(mcc, int16(c.MCC)), append(mnc, int16(c.MNC)), append(area, int32(c.Area)), append(cell, c.Cell)
	}
	rows, err := tx.QueryContext(ctx, `SELECT l.mcc, l.mnc, l.area, l.cell, l.lat, l.lon, l.region
		FROM unnest($1::smallint[], $2::smallint[], $3::int[], $4::bigint[]) AS u(mcc, mnc, area, cell)
		JOIN location_cells l ON l.mcc = u.mcc AND l.mnc = u.mnc AND l.area = u.area AND l.cell = u.cell`,
		mcc, mnc, area, cell)
	if err != nil {
		return nil, fmt.Errorf("radio cells: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var c RadioCell
		var p radioPos
		if err := rows.Scan(&c.MCC, &c.MNC, &c.Area, &c.Cell, &p.lat, &p.lon, &p.region); err != nil {
			return nil, err
		}
		out[c.Label()] = p
	}
	return out, rows.Err()
}
