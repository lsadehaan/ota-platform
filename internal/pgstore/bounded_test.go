package pgstore

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"ota-platform/internal/cardgroup"
	"ota-platform/internal/pipeline"
	"ota-platform/internal/store"
	"ota-platform/internal/testdb"
)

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
	testdb.History(t, database, old, other, days)
	t.Cleanup(func() { database.Exec(`DELETE FROM message_events WHERE card_id IN (?, ?)`, other, card) })
	f.state(camp, card, "awaiting_por", time.Second)
	testdb.Totals(t, database, camp)
	m := made(card)
	m.CampaignID = camp
	if err := insertMessageEvents(ctx, database, []pipeline.MessageEvent{m}, nil); err != nil {
		t.Fatal(err)
	}

	rec := testdb.NewRecorder()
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
			_, err := c.readOpenCards(ctx, &ownedCampaign{id: campID, key: camp}, []int16{cardgroup.Of(cardID)})
			return err
		}},
		{"stored answers", 1, func() error {
			r := loadedCard{id: cardID}
			r.state.Counter, r.state.LastMsgID = 1, m.MessageID
			_, err := c.readStored(ctx, &ownedCampaign{id: campID, key: camp}, []loadedCard{r})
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
		{"SMS without a receipt", 1, func() error { _, err := g.Outstanding(ctx, m.MessageID); return err }},
		{"abort", 2, func() error { _, err := q.AbortCampaign(ctx, nil, campID, time.Now()); return err }},
		{"retry", 2, func() error { _, err := q.ResetFailedCards(ctx, nil, campID, 1, time.Now()); return err }},
	} {
		t.Run(query.name, func(t *testing.T) {
			rec.Take()
			if err := query.run(); err != nil {
				t.Fatal(err)
			}
			for _, sql := range rec.Take() {
				testdb.Bounded(t, database, query.days, sql)
			}
		})
	}
}
