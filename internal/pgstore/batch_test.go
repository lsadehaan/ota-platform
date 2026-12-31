package pgstore

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"ota-platform/internal/pipeline"
	"ota-platform/internal/testdb"
)

// A batch is written again when its commit was not confirmed. The same change
// has the same time, so its row is found and stays as it is; the new rows of
// the batch are added.
func TestCardStateBatchWithStoredRows(t *testing.T) {
	database := testdb.DB(t)
	campaignID, stored, fresh := uuid.NewString(), uuid.NewString(), uuid.NewString()
	t.Cleanup(func() { database.Exec(`DELETE FROM card_states WHERE campaign_id = ?`, campaignID) })
	ctx := context.Background()
	first := stateChange(campaignID, stored, 1)
	if err := writeCardStateBatch(ctx, database, []pipeline.CardStateChange{first}, zap.NewNop()); err != nil {
		t.Fatal(err)
	}
	again := first
	again.LastError = "written again"
	if err := writeCardStateBatch(ctx, database, []pipeline.CardStateChange{again, stateChange(campaignID, fresh, 1)}, zap.NewNop()); err != nil {
		t.Fatalf("a batch with a stored row: %v", err)
	}
	if n := storedRows(t, database, campaignID); n != 2 {
		t.Fatalf("%d rows, want 2", n)
	}
	var lastError string
	if err := database.Raw(`SELECT last_error FROM card_states WHERE campaign_id = ? AND card_id = ?`, campaignID, stored).
		Scan(&lastError).Error; err != nil || lastError != "" {
		t.Fatalf("the stored row changed: %q %v", lastError, err)
	}
}

// Any other error is returned: the writer retries and then stops the engine.
func TestCardStateBatchReturnsOtherErrors(t *testing.T) {
	database := testdb.DB(t)
	hideStates(t, database)
	err := writeCardStateBatch(context.Background(), database, []pipeline.CardStateChange{stateChange(uuid.NewString(), uuid.NewString(), 1)}, zap.NewNop())
	if err == nil {
		t.Fatalf("error %v, want the INSERT's", err)
	}
}
