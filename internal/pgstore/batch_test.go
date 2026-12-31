package pgstore

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"ota-platform/internal/db"
	"ota-platform/internal/pipeline"
	"ota-platform/internal/store"
	"ota-platform/internal/testdb"
)

// A batch is written again when its commit was not confirmed. The same change
// has the same time, so its row is found and stays as it is; the new rows of
// the batch are added.
func TestCardStateBatchWithStoredRows(t *testing.T) {
	database := testdb.DB(t)
	stored, fresh := uuid.NewString(), uuid.NewString()
	campaignID := startedCampaign(t, database, stored, fresh)
	ctx := context.Background()
	first := stateChange(campaignID, stored, 1)
	if _, err := writeCardStateBatch(ctx, database, testEngine(t, database), []pipeline.CardStateChange{first}, zap.NewNop()); err != nil {
		t.Fatal(err)
	}
	again := first
	again.LastError = "written again"
	if _, err := writeCardStateBatch(ctx, database, testEngine(t, database), []pipeline.CardStateChange{again, stateChange(campaignID, fresh, 1)}, zap.NewNop()); err != nil {
		t.Fatalf("a batch with a stored row: %v", err)
	}
	if n := storedRows(t, database, campaignID); n != 4 {
		t.Fatalf("%d rows, want 4", n)
	}
	var lastError string
	if err := database.Raw(`SELECT last_error FROM card_states WHERE campaign_id = ? AND card_id = ? AND transition_seq = 1`, campaignID, stored).
		Scan(&lastError).Error; err != nil || lastError != "" {
		t.Fatalf("the stored row changed: %q %v", lastError, err)
	}
}

// Totals stay equal to the card states while writers write batches twice,
// failed cards are retried and in the end the campaign is aborted, all at the
// same time. After the abort no state is stored, and a send says so.
func TestTotalsFollowTheStates(t *testing.T) {
	database := testdb.DB(t)
	ctx := context.Background()
	const writers, perWriter = 4, 60
	cards := make([]string, writers*perWriter)
	for i := range cards {
		cards[i] = uuid.NewString()
	}
	campaign := startedCampaign(t, database, cards...)
	id := uuid.MustParse(campaign)
	q := NewQueryStore(database)
	check := func(when string) store.CampaignStats {
		t.Helper()
		var stats, states store.CampaignStats
		if err := database.Transaction(func(tx *gorm.DB) error {
			err := lockTotals(tx, id)
			if err == nil {
				stats, err = NewQueryStore(tx).CampaignStats(ctx, id)
			}
			if err == nil {
				states, err = CountCampaign(ctx, tx, id)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if stats != states || stats.Total != int64(len(cards)) {
			t.Errorf("%s: totals %+v, states %+v", when, stats, states)
		}
		return stats
	}

	var wg sync.WaitGroup
	var refusedSends atomic.Int64
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mine := cards[w*perWriter : (w+1)*perWriter]
			for {
				// Read what is stored (a retry may have changed it) and move on.
				var batch []pipeline.CardStateChange
				for _, card := range mine {
					var st db.CardExecutionState
					if err := database.Raw(`SELECT * FROM campaign_cards(?, now() - INTERVAL '1 hour') WHERE card_group = card_group(?) AND card_id = ?`,
						campaign, card, card).Take(&st).Error; err != nil {
						t.Error(err)
						return
					}
					next := map[string]string{"pending": "awaiting_dlr", "awaiting_dlr": "failed"}[st.Status]
					if next == "" {
						continue
					}
					ev := stateChange(campaign, card, st.TransitionSeq+1)
					ev.Status, ev.Was = next, st.Status
					batch = append(batch, ev)
					if next == "awaiting_dlr" && len(batch)%3 == 0 { // two changes in one batch
						last := stateChange(campaign, card, st.TransitionSeq+2)
						last.Status, last.Was = "failed", next
						batch = append(batch, last)
					}
				}
				for range 2 { // the first answer was lost: written again
					refused, err := writeCardStateBatch(ctx, database, testEngine(t, database), batch, zap.NewNop())
					if err != nil {
						t.Error(err)
						return
					}
					if len(refused) > 0 {
						if !errors.Is(refused.of(batch[0]), pipeline.ErrCampaignEnded) {
							t.Errorf("refused: %v", refused.of(batch[0]))
						}
						refusedSends.Add(1)
						return
					}
				}
			}
		}()
	}
	for range 10 {
		time.Sleep(50 * time.Millisecond)
		check("while writing")
		if _, err := q.ResetFailedCards(ctx, nil, id, 1, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := q.AbortCampaign(ctx, nil, id, time.Now()); err != nil {
		t.Fatal(err)
	}
	if st := check("after the abort"); st.Pending+st.InProgress != 0 || st.Skipped == 0 {
		t.Errorf("after the abort: %+v", st)
	}
	wg.Wait()
	check("at the end")
	if refusedSends.Load() == 0 {
		t.Error("no writer met the abort")
	}
}

// A campaign whose old states were dropped cannot be retried: it could never
// be closed again.
func TestRetryNeedsAllStates(t *testing.T) {
	database := testdb.DB(t)
	one, two := uuid.NewString(), uuid.NewString()
	campaign := startedCampaign(t, database, one, two)
	for _, card := range []string{one, two} {
		ev := stateChange(campaign, card, 1)
		ev.Status = "failed"
		if _, err := writeCardStateBatch(context.Background(), database, testEngine(t, database), []pipeline.CardStateChange{ev}, zap.NewNop()); err != nil {
			t.Fatal(err)
		}
	}
	database.Exec(`DELETE FROM card_states WHERE campaign_id = ? AND card_id = ?`, campaign, two)
	var differ *store.TotalsError
	if _, err := NewQueryStore(database).ResetFailedCards(context.Background(), nil, uuid.MustParse(campaign), 1, time.Now()); !errors.As(err, &differ) {
		t.Fatalf("retry without all states: %v", err)
	}
	if n := storedRows(t, database, campaign); n != 2 {
		t.Fatalf("%d rows, want the 2 of the first card", n)
	}
}

// Wrong totals keep a campaign from being closed.
func TestFinishCampaignChecksTotals(t *testing.T) {
	database := testdb.DB(t)
	ctx := context.Background()
	card := uuid.NewString()
	campaign := startedCampaign(t, database, card)
	id, q := uuid.MustParse(campaign), NewQueryStore(database)
	if status, _, err := q.FinishCampaign(ctx, id); status != "" || err != nil {
		t.Fatalf("with an open card: %q %v", status, err)
	}
	done := stateChange(campaign, card, 1)
	done.Status = "completed"
	if _, err := writeCardStateBatch(ctx, database, testEngine(t, database), []pipeline.CardStateChange{done}, zap.NewNop()); err != nil {
		t.Fatal(err)
	}
	database.Exec(`UPDATE campaign_totals SET completed = 2 WHERE campaign_id = ?`, id)
	var differ *store.TotalsError
	if status, _, err := q.FinishCampaign(ctx, id); status != "" || !errors.As(err, &differ) {
		t.Fatalf("with wrong totals: %q %v", status, err)
	}
	testdb.Totals(t, database, campaign)
	if ids, err := q.CampaignsDone(ctx); err != nil || !slices.Contains(ids, id) {
		t.Fatalf("done: %v %v", ids, err)
	}
	if status, _, err := q.FinishCampaign(ctx, id); status != "completed" || err != nil {
		t.Fatalf("with right totals: %q %v", status, err)
	}
}

// Any other error is returned: the writer retries and then stops the engine.
func TestCardStateBatchReturnsOtherErrors(t *testing.T) {
	database := testdb.DB(t)
	hideStates(t, database)
	_, err := writeCardStateBatch(context.Background(), database, testEngine(t, database), []pipeline.CardStateChange{stateChange(uuid.NewString(), uuid.NewString(), 1)}, zap.NewNop())
	if err == nil {
		t.Fatalf("error %v, want the INSERT's", err)
	}
}
