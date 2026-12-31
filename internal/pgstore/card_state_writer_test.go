package pgstore

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"ota-platform/internal/pipeline"
	"ota-platform/internal/testdb"
)

// hideStates makes every card state write fail until the returned function
// puts the table back.
func hideStates(t *testing.T, database *gorm.DB) func() {
	t.Helper()
	if err := database.Exec(`ALTER TABLE card_states RENAME TO card_states_hidden`).Error; err != nil {
		t.Fatal(err)
	}
	restored := false
	restore := func() {
		if !restored {
			restored = true
			if err := database.Exec(`ALTER TABLE card_states_hidden RENAME TO card_states`).Error; err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Cleanup(restore)
	return restore
}

func stateChange(campaignID, cardID string, seq int64) pipeline.CardStateChange {
	return pipeline.CardStateChange{CampaignID: campaignID, CardID: cardID, Status: "awaiting_dlr", Was: "pending", CurrentStep: 1,
		TransitionSeq: seq, Counter: 7, Timestamp: time.Now()}
}

// startedCampaign makes a running campaign with a pending state for each card.
func startedCampaign(t *testing.T, database *gorm.DB, cards ...string) string {
	t.Helper()
	id := uuid.NewString()
	exec := func(sql string, args ...any) {
		if err := database.Exec(sql, args...).Error; err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO campaigns (id, name, status, started_at) VALUES (?, 'writer-test', 'running', now())`, id)
	t.Cleanup(func() {
		database.Exec(`DELETE FROM card_states WHERE campaign_id = ?`, id)
		database.Exec(`DELETE FROM campaigns WHERE id = ?`, id)
	})
	for _, card := range cards {
		exec(`INSERT INTO card_states (campaign_id, card_group, card_id, transition_seq, updated_at, status, current_step)
			VALUES (?, card_group(?), ?, 0, now(), 'pending', 1)`, id, card, card)
	}
	testdb.Totals(t, database, id)
	return id
}

func storedRows(t *testing.T, database *gorm.DB, campaignID string) int64 {
	t.Helper()
	var n int64
	if err := database.Raw(`SELECT count(*) FROM card_states WHERE campaign_id = ?`, campaignID).Scan(&n).Error; err != nil {
		t.Fatal(err)
	}
	return n
}

// A batch that cannot be written is retried until the database takes it, and
// a durable write returns only then. Before, the batch was logged and dropped.
func TestCardStateWriterRetriesInsteadOfDropping(t *testing.T) {
	database := testdb.DB(t)
	one, two := uuid.NewString(), uuid.NewString()
	campaignID := startedCampaign(t, database, one, two)

	ch := make(chan pipeline.CardStateChange, 10)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go RunCardStateWriter(ctx, ch, database, CardStateWriterConfig{MaxBatch: 100, FlushInterval: 20 * time.Millisecond, FailStop: time.Minute, Engine: testEngine(t, database)}, zap.NewNop())
	w := pipeline.NewChannelCardStateWriter(pipeline.CardStateShards{ch})

	restore := hideStates(t, database)
	if err := w.WriteCardState(ctx, stateChange(campaignID, one, 1)); err != nil {
		t.Fatal(err)
	}
	durable := make(chan error, 1)
	go func() { durable <- w.WriteCardStateDurable(ctx, stateChange(campaignID, two, 1)) }()

	select {
	case err := <-durable:
		t.Fatalf("durable write returned while the database refused it: %v", err)
	case <-time.After(400 * time.Millisecond):
	}
	restore()
	select {
	case err := <-durable:
		if err != nil {
			t.Fatalf("durable write: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("durable write did not return after the database came back")
	}
	if n := storedRows(t, database, campaignID); n != 4 {
		t.Fatalf("%d rows stored, want 4 (none dropped)", n)
	}
}

// When the writes keep failing, the writer gives up after FailStop and calls
// OnFatal (the engine stops), and the waiting send gets an error.
func TestCardStateWriterFailStop(t *testing.T) {
	database := testdb.DB(t)
	ch := make(chan pipeline.CardStateChange, 10)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fatal := make(chan error, 1)
	go RunCardStateWriter(ctx, ch, database, CardStateWriterConfig{
		MaxBatch: 100, FlushInterval: time.Hour, FailStop: 300 * time.Millisecond,
		OnFatal: func(err error) { fatal <- err },
	}, zap.NewNop())

	hideStates(t, database)
	err := pipeline.NewChannelCardStateWriter(pipeline.CardStateShards{ch}).WriteCardStateDurable(ctx, stateChange(uuid.NewString(), uuid.NewString(), 1))
	if !errors.Is(err, errWriterStopped) {
		t.Fatalf("durable write: %v, want errWriterStopped", err)
	}
	select {
	case <-fatal:
	default:
		t.Fatal("OnFatal not called")
	}
}
