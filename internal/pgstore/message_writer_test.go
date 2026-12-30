package pgstore

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"ota-platform/internal/pipeline"
	"ota-platform/internal/testdb"
)

// A durable message log update returns once it is committed, without waiting
// for the flush interval: also when its create is still pending in the same
// writer (the update is merged into it). An update whose row was never
// created says so.
func TestMessageWriterDurableUpdate(t *testing.T) {
	database := testdb.DB(t)
	campaignID, cardID := uuid.NewString(), uuid.NewString()
	t.Cleanup(func() { database.Exec(`DELETE FROM message_history WHERE card_id = ?`, cardID) })

	ch := make(chan pipeline.MessageLogAction, 10)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// An hour: only a durable action makes the writer flush in this test.
	go RunMessageWriter(ctx, ch, database, MessageWriterConfig{MaxBatch: 100, FlushInterval: time.Hour}, zap.NewNop())
	logs := pipeline.NewLogProducer(pipeline.MessageLogShards{ch}, false)

	storedPoR := func(id string) (status string, por bool) {
		t.Helper()
		var row struct {
			Status string
			PoR    *string `gorm:"column:por"`
		}
		if err := database.Raw(`SELECT status, por::text AS por FROM message_history WHERE id = ?`, id).Scan(&row).Error; err != nil {
			t.Fatal(err)
		}
		return row.Status, row.PoR != nil
	}
	mt := func() string {
		id := uuid.NewString()
		if err := logs.Publish(ctx, pipeline.MessageLogAction{Action: "create", Log: &pipeline.MessageLogEntry{
			ID: id, CampaignID: campaignID, CardID: cardID, Direction: "MT", Status: "sent", CreatedAt: time.Now()}}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	porUpdate := func(id string) pipeline.MessageLogAction {
		return pipeline.MessageLogAction{Action: "update", ID: id, Updates: map[string]interface{}{
			"status": "processed", "por": &pipeline.PoR{StatusCode: 0, OK: true, LastSW: "9000"}}}
	}
	wctx, wcancel := context.WithTimeout(ctx, 5*time.Second)
	defer wcancel()

	// The create is still pending: the update goes into it, both committed.
	first := mt()
	if err := logs.PublishDurable(wctx, porUpdate(first)); err != nil {
		t.Fatalf("durable update with a pending create: %v", err)
	}
	if status, por := storedPoR(first); status != "processed" || !por {
		t.Fatalf("after the durable update: status %q, PoR stored %v", status, por)
	}

	// The row is stored already: the update is written at once.
	second := mt()
	if err := logs.PublishDurable(wctx, pipeline.MessageLogAction{Action: "update", ID: second,
		Updates: map[string]interface{}{"status": "submitted"}}); err != nil {
		t.Fatal(err)
	}
	if err := logs.PublishDurable(wctx, porUpdate(second)); err != nil {
		t.Fatalf("durable update of a stored row: %v", err)
	}
	if status, por := storedPoR(second); status != "processed" || !por {
		t.Fatalf("after the durable update: status %q, PoR stored %v", status, por)
	}

	// No row to update.
	if err := logs.PublishDurable(wctx, porUpdate(uuid.NewString())); !errors.Is(err, errMessageRowMissing) {
		t.Fatalf("update without a row: %v, want %v", err, errMessageRowMissing)
	}
}
