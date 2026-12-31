package pgstore

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"ota-platform/internal/pipeline"
	"ota-platform/internal/store"
	"ota-platform/internal/testdb"
)

// recorder keeps the statements that GORM ran, with their values filled in.
type recorder struct {
	logger.Interface
	sql []string
}

func (r *recorder) LogMode(logger.LogLevel) logger.Interface { return r }
func (r *recorder) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	s, _ := fc()
	r.sql = append(r.sql, s)
}

var chunkScan = regexp.MustCompile(`(?m)on (_hyper_\d+_\d+_chunk)\b.*$`)

// chunksRead runs the statement and returns the chunks it really read.
func chunksRead(t *testing.T, database *gorm.DB, sql string) map[string]bool {
	t.Helper()
	var lines []string
	if err := database.Raw("EXPLAIN (ANALYZE, COSTS OFF, TIMING OFF) " + strings.ReplaceAll(sql, "?", "??")).Scan(&lines).Error; err != nil {
		t.Fatalf("%v\n%s", err, sql)
	}
	out := map[string]bool{}
	for _, l := range lines {
		if m := chunkScan.FindStringSubmatch(l); m != nil && !strings.Contains(l, "never executed") {
			out[m[1]] = true
		}
	}
	return out
}

// Every query of the engine and the API on message_events and card_states is
// bounded in time: with 40 days of history it reads only the days of the
// campaign or the message it is about. A new query without a bound fails here.
func TestQueriesAreBounded(t *testing.T) {
	database := testdb.DB(t)
	ctx := context.Background()
	const days = 40
	f := newCardFixture(t)
	card := f.card()
	old := f.campaign("completed", time.Now().AddDate(0, 0, -days))
	camp := f.campaign("running", time.Now().Add(-time.Minute))
	f.exec(`UPDATE cards SET created_at = now() - INTERVAL '1 minute' WHERE id = ?`, card)
	f.exec(`UPDATE campaigns SET created_at = started_at WHERE id IN (?, ?)`, old, camp)
	f.exec(`INSERT INTO campaign_targets (campaign_id, card_id) VALUES (?, ?)`, camp, card)
	other := uuid.NewString()
	for d := 1; d <= days; d++ {
		f.exec(`INSERT INTO card_states (campaign_id, card_group, card_id, transition_seq, updated_at, status)
			VALUES (?, card_group(?), ?, ?, now() - make_interval(days => ?), 'completed')`, old, other, other, d, d)
		f.exec(`INSERT INTO message_events (message_id, sent_at, event_at, event, card_id, campaign_id, direction, status, smpp_message_id)
			SELECT id, message_time(id), now(), 0, ?, ?, 'MT', 'sent', 'bounded' FROM (SELECT (lpad(to_hex((extract(epoch FROM now())*1000)::bigint
			- ?::bigint * 86400000), 12, '0') || '7' || substr(md5(random()::text), 1, 3) || '8' || substr(md5(random()::text), 1, 15))::uuid AS id) i`,
			other, old, d)
	}
	t.Cleanup(func() { database.Exec(`DELETE FROM message_events WHERE card_id IN (?, ?)`, other, card) })
	f.state(camp, card, "awaiting_por", time.Second)
	testdb.Totals(t, database, camp)
	m := made(card)
	m.CampaignID = camp
	if err := insertMessageEvents(ctx, database, []pipeline.MessageEvent{m}, nil); err != nil {
		t.Fatal(err)
	}

	rec := &recorder{Interface: logger.Discard}
	db := database.Session(&gorm.Session{Logger: rec})
	q, g, c := NewQueryStore(db), NewGatewayCoordinationStore(db, nil), NewOwner(db, "test", zap.NewNop())
	campID, cardID, msgID := uuid.MustParse(camp), uuid.MustParse(card), uuid.MustParse(m.MessageID)
	for _, query := range []struct {
		name string
		days int // chunks of each table it may read
		run  func() error
	}{
		{"stats", 2, func() error { _, err := q.CampaignStats(ctx, campID); return err }},
		{"campaign cards", 2, func() error {
			_, _, err := q.ListCampaignCards(ctx, store.CampaignCardFilter{CampaignID: campID, Status: "awaiting_por"})
			return err
		}},
		{"open cards", 2, func() error {
			_, err := c.readOpenCards(ctx, &ownedCampaign{id: campID, key: camp})
			return err
		}},
		{"card state", 2, func() error { _, err := q.GetCardState(ctx, cardID); return err }},
		{"state of a card in a campaign", 2, func() error { _, err := c.GetCardState(ctx, camp, card); return err }},
		{"message", 1, func() error { _, err := q.GetMessage(ctx, msgID); return err }},
		{"PoRs", 1, func() error { _, err := q.MessagePoRs(ctx, []uuid.UUID{msgID}); return err }},
		{"messages of a campaign", 2, func() error {
			_, _, err := q.ListMessages(ctx, store.MessageFilter{CampaignID: &campID, Status: "sent"})
			return err
		}},
		{"messages of a card", 2, func() error { _, _, err := q.ListMessages(ctx, store.MessageFilter{CardID: &cardID}); return err }},
		{"all messages", unfilteredMessageDays + 1, func() error { _, _, err := q.ListMessages(ctx, store.MessageFilter{}); return err }},
		{"activity", unfilteredMessageDays + 1, func() error { _, err := q.RecentActivity(ctx, 50); return err }},
		{"metrics", 2, func() error { _, err := q.MessageMetrics(ctx, time.Now().Add(-24*time.Hour)); return err }},
		{"throughput", 2, func() error { _, err := q.MinuteThroughput(ctx); return err }},
		{"errors", 2, func() error { _, err := q.ErrorSummary(ctx, time.Now().Add(-24*time.Hour), &campID); return err }},
		{"receipt", 8, func() error { _, err := g.FindMT(ctx, "bounded"); return err }},
		{"receipts of parts", 1, func() error { _, err := g.PartReceipts(ctx, m.MessageID); return err }},
		{"abort", 2, func() error { _, err := q.AbortCampaign(ctx, nil, campID, time.Now()); return err }},
		{"retry", 2, func() error { _, err := q.ResetFailedCards(ctx, nil, campID, 1, time.Now()); return err }},
	} {
		t.Run(query.name, func(t *testing.T) {
			rec.sql = nil
			if err := query.run(); err != nil {
				t.Fatal(err)
			}
			for _, sql := range rec.sql {
				if chunks := chunksRead(t, database, sql); len(chunks) > query.days {
					t.Errorf("reads %d chunks, at most %d expected:\n%s", len(chunks), query.days, sql)
				}
			}
		})
	}
}
