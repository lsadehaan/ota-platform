package pgstore

import (
	"context"
	"slices"
	"testing"
	"time"

	"go.uber.org/zap/zaptest"

	"ota-platform/internal/pipeline"
)

// The counter of the step's packet and the doubt about an earlier attempt
// survive a restart, and an unknown card has its own count.
func TestCardStateUnknownOutcome(t *testing.T) {
	f := newCardFixture(t)
	ctx := context.Background()
	card := f.card()
	camp := startedCampaign(t, f.db, card)
	engine := testEngine(t, f.db)
	was := "pending"
	var mayHaveRun []string
	write := func(status string, seq int64, counter int64) {
		t.Helper()
		if _, err := writeCardStateBatch(ctx, f.db, engine, []pipeline.CardStateChange{{CampaignID: camp, CardID: card, Status: status, Was: was,
			CurrentStep: 1, TransitionSeq: seq, Counter: counter, MayHaveRun: mayHaveRun, Timestamp: time.Now()}}, zaptest.NewLogger(t)); err != nil {
			t.Fatal(err)
		}
		was = status
	}
	const counter = 0xfedcba9876 // 5 octets
	mayHaveRun = []string{"m1", "m2"}
	write("pending", 1, counter)
	mayHaveRun = nil
	s := startOwner(t, f.db)
	st, err := s.GetCardState(ctx, camp, card)
	if err != nil || st == nil || st.Counter != counter || !slices.Equal(st.MayHaveRun, []string{"m1", "m2"}) {
		t.Fatalf("after a restart: %+v %v", st, err)
	}

	engine = s.ID()
	write("unknown", 2, 0)
	var n int64
	f.db.Raw(`SELECT unknown FROM campaign_stats WHERE campaign_id = ? AND total = 1 AND failed = 0`, camp).Scan(&n)
	if n != 1 {
		t.Fatalf("unknown cards: %d", n)
	}

	// Its final state is read from the database once the memory has let it go.
	if st, _ = s.GetCardState(ctx, camp, card); st == nil || st.Status != "pending" {
		t.Fatalf("in memory: %+v", st)
	}
	f.set(s, camp, card, "unknown")
	s.EvictCardState(camp, card)
	if st, _ = s.GetCardState(ctx, camp, card); st == nil || st.Status != "unknown" || st.LastMsgID != "" {
		t.Fatalf("after its end: %+v", st)
	}
}
