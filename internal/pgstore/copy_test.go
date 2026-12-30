package pgstore

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"ota-platform/internal/pipeline"
	"ota-platform/internal/testdb"
)

// Recovery can write rows a second time: the stored ones stay as they are, the
// new ones of the same batch are added.
func TestCardStateBatchWithStoredRows(t *testing.T) {
	database := testdb.DB(t)
	campaignID, stored, fresh := uuid.NewString(), uuid.NewString(), uuid.NewString()
	t.Cleanup(func() { database.Exec(`DELETE FROM card_execution_states WHERE campaign_id = ?`, campaignID) })
	ctx := context.Background()
	if err := writeCardStateBatch(ctx, database, []pipeline.CardStateChange{stateChange(campaignID, stored, 1)}, zap.NewNop()); err != nil {
		t.Fatal(err)
	}
	again := stateChange(campaignID, stored, 1)
	again.LastError = "written again"
	if err := writeCardStateBatch(ctx, database, []pipeline.CardStateChange{again, stateChange(campaignID, fresh, 1)}, zap.NewNop()); err != nil {
		t.Fatalf("a batch with a stored row: %v", err)
	}
	if n := storedRows(t, database, campaignID); n != 2 {
		t.Fatalf("%d rows, want 2", n)
	}
	var lastError string
	if err := database.Raw(`SELECT last_error FROM card_execution_states WHERE campaign_id = ? AND card_id = ?`, campaignID, stored).
		Scan(&lastError).Error; err != nil || lastError != "" {
		t.Fatalf("the stored row changed: %q %v", lastError, err)
	}
}

// Any other error is returned: the writer retries and then stops the engine.
func TestCardStateBatchReturnsOtherErrors(t *testing.T) {
	database := testdb.DB(t)
	hideStates(t, database)
	err := writeCardStateBatch(context.Background(), database, []pipeline.CardStateChange{stateChange(uuid.NewString(), uuid.NewString(), 1)}, zap.NewNop())
	if err == nil || isDuplicateKey(err) {
		t.Fatalf("error %v, want the COPY's", err)
	}
}

func newMessageRow(t *testing.T, cardID string) (string, *msgWriterRow) {
	t.Helper()
	id := uuid.NewString()
	row, err := convertLogEntry(&pipeline.MessageLogEntry{ID: id, CardID: cardID, Direction: "MT", Status: "sent", CreatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	return id, row
}

func TestMessageBatchWithStoredRows(t *testing.T) {
	database := testdb.DB(t)
	cardID := uuid.NewString()
	t.Cleanup(func() { database.Exec(`DELETE FROM message_history WHERE card_id = ?`, cardID) })
	ctx := context.Background()
	a, rowA := newMessageRow(t, cardID)
	b, rowB := newMessageRow(t, cardID)
	if err := flushMessageCreates(ctx, database, map[string]*msgWriterRow{a: rowA}, zap.NewNop()); err != nil {
		t.Fatal(err)
	}
	if err := flushMessageCreates(ctx, database, map[string]*msgWriterRow{a: rowA, b: rowB}, zap.NewNop()); err != nil {
		t.Fatalf("a batch with a stored row: %v", err)
	}
	var n int64
	if err := database.Raw(`SELECT count(*) FROM message_history WHERE card_id = ?`, cardID).Scan(&n).Error; err != nil || n != 2 {
		t.Fatalf("%d rows (%v), want 2", n, err)
	}
}

// Messages that cannot be stored are tried again at the next flushes; a
// durable one is answered with the error at once.
func TestMessageWriterRetriesCreates(t *testing.T) {
	database := testdb.DB(t)
	cardID := uuid.NewString()
	if err := database.Exec(`ALTER TABLE message_history RENAME TO message_history_hidden`).Error; err != nil {
		t.Fatal(err)
	}
	restored := false
	restore := func() {
		if !restored {
			restored = true
			if err := database.Exec(`ALTER TABLE message_history_hidden RENAME TO message_history`).Error; err != nil {
				t.Error(err)
			}
		}
	}
	t.Cleanup(func() {
		restore()
		database.Exec(`DELETE FROM message_history WHERE card_id = ?`, cardID)
	})

	ch := make(chan pipeline.MessageLogAction, 10)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		RunMessageWriter(ctx, ch, database, MessageWriterConfig{MaxBatch: 100, FlushInterval: time.Hour}, zap.NewNop())
		close(done)
	}()
	create := func(ack chan<- error) string {
		id := uuid.NewString()
		ch <- pipeline.MessageLogAction{Action: "create", Done: ack,
			Log: &pipeline.MessageLogEntry{ID: id, CardID: cardID, Direction: "MT", Status: "sent", CreatedAt: time.Now()}}
		return id
	}
	kept := create(nil)
	ack := make(chan error, 1)
	create(ack)
	if err := <-ack; err == nil {
		t.Fatal("a durable create was acknowledged without a table")
	}
	restore()
	cancel() // the shutdown flush tries again
	<-done
	var ids []string
	if err := database.Raw(`SELECT id::text FROM message_history WHERE card_id = ?`, cardID).Scan(&ids).Error; err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 || ids[0] != kept {
		t.Fatalf("stored %v, want only %s", ids, kept)
	}
}
