package pgstore

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"ota-platform/internal/pipeline"
	"ota-platform/internal/testdb"
)

// The SMS of a message that were accepted and have no receipt.
func TestOutstanding(t *testing.T) {
	database := testdb.DB(t)
	card := uuid.NewString()
	t.Cleanup(func() { database.Exec(`DELETE FROM message_events WHERE card_id = ?`, card) })
	m := made(card)
	event := func(kind int16, part int16, smppID string) pipeline.MessageEvent {
		return pipeline.MessageEvent{MessageID: m.MessageID, CardID: card, CampaignID: m.CampaignID, Event: kind, Part: part, Parts: 3,
			At: time.Now().UTC(), SMPPMessageID: smppID, Status: "submitted"}
	}
	g := NewGatewayCoordinationStore(database, nil)
	want := func(ids ...string) {
		t.Helper()
		got, err := g.Outstanding(context.Background(), m.MessageID)
		if err != nil || len(got) != len(ids) || len(ids) == 1 && got[0] != ids[0] {
			t.Fatalf("%v, %v, want %v", got, err, ids)
		}
	}
	store := func(ev ...pipeline.MessageEvent) {
		t.Helper()
		if err := insertMessageEvents(context.Background(), database, ev, nil); err != nil {
			t.Fatal(err)
		}
	}
	store(m)
	want()
	store(event(pipeline.EventAccepted, 1, "a"), event(pipeline.EventAccepted, 2, "b"), event(pipeline.EventPartReceipt, 1, "a"))
	want("b")
	store(event(pipeline.EventPartReceipt, 2, "b"))
	want()
}
