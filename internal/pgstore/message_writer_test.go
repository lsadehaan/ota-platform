package pgstore

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"ota-platform/internal/execstate"
	"ota-platform/internal/msgid"
	"ota-platform/internal/pipeline"
	"ota-platform/internal/store"
	"ota-platform/internal/testdb"
)

func deleteMessages(t *testing.T, database *gorm.DB, cardID string) {
	t.Cleanup(func() { database.Exec(`DELETE FROM message_events WHERE card_id = ?`, cardID) })
}

func made(cardID string) pipeline.MessageEvent {
	return pipeline.MessageEvent{MessageID: msgid.New(), CardID: cardID, Event: pipeline.EventMade, At: time.Now(),
		Direction: "MT", MSISDN: "31600000001", Status: "sent", RawPayload: []byte{1}, SecuredPayload: []byte{2}}
}

// The events of a message read as one message, in the order they happened,
// however they were written.
func TestMessageIsItsEvents(t *testing.T) {
	database := testdb.DB(t)
	ctx := context.Background()
	cardID := uuid.NewString()
	deleteMessages(t, database, cardID)
	m := made(cardID)
	at := func(s int) time.Time { return m.At.Add(time.Duration(s) * time.Second) }
	text := func(s string) *string { return &s }
	event := func(kind int16, s int) pipeline.MessageEvent {
		return pipeline.MessageEvent{MessageID: m.MessageID, CardID: cardID, Event: kind, At: at(s)}
	}
	accepted, receipt, timeout, answer := event(pipeline.EventAccepted, 1), event(pipeline.EventReceipt, 2), event(pipeline.EventTimeout, 3), event(pipeline.EventAnswer, 4)
	accepted.Part, accepted.Parts, accepted.SMPPMessageID, accepted.Status = 1, 1, "smsc-"+m.MessageID, "submitted"
	receipt.DLRStatus, receipt.Error, receipt.ServingNode, receipt.DeliverReport = "UNKNOWN", text("not known"), "3197", []byte{3}
	timeout.Status, timeout.Error = "timeout", text("no answer")
	answer.Status, answer.Error, answer.MOID, answer.PoR = "processed", text(""), msgid.New(), &pipeline.PoR{OK: true, LastSW: "9000"}

	q := NewQueryStore(database)
	id := uuid.MustParse(m.MessageID)
	if err := insertMessageEvents(ctx, database, []pipeline.MessageEvent{answer, accepted}, zap.NewNop()); err != nil {
		t.Fatal(err)
	}
	if got, err := q.GetMessage(ctx, id); err != nil || got != nil {
		t.Fatalf("a message without its first event: %+v %v", got, err)
	}
	// The second batch has rows that are stored already, as after a commit
	// whose answer was lost.
	if err := insertMessageEvents(ctx, database, []pipeline.MessageEvent{timeout, m, answer, receipt, accepted}, zap.NewNop()); err != nil {
		t.Fatal(err)
	}
	var n int64
	database.Raw(`SELECT count(*) FROM message_events WHERE card_id = ?`, cardID).Scan(&n)
	if n != 5 {
		t.Fatalf("%d events, want 5", n)
	}
	got, err := q.GetMessage(ctx, id)
	if err != nil || got == nil {
		t.Fatalf("message: %v %v", got, err)
	}
	if got.Status != "processed" || *got.ErrorCode != "" || *got.DLRStatus != "UNKNOWN" || *got.ServingNode != "3197" ||
		*got.SMPPMessageID != accepted.SMPPMessageID || got.MOID.String() != answer.MOID || len(got.PoR) == 0 ||
		got.Direction != "MT" || got.MSISDN != m.MSISDN || !got.CreatedAt.Equal(msgid.Time(id)) || got.UpdatedAt.Sub(at(4)).Abs() > time.Millisecond {
		t.Fatalf("message: %+v", got)
	}
	card := uuid.MustParse(cardID)
	for status, want := range map[string]int64{"": 1, "processed": 1, "timeout": 0} {
		if _, total, err := q.ListMessages(ctx, store.MessageFilter{CardID: &card, Status: status, From: m.At.Add(-time.Hour)}); err != nil || total != want {
			t.Fatalf("list with status %q: %d %v", status, total, err)
		}
	}
	pors, err := q.MessagePoRs(ctx, []uuid.UUID{id, uuid.New()})
	if err != nil || len(pors) != 1 || len(pors[id]) == 0 {
		t.Fatalf("PoRs: %v %v", pors, err)
	}

	// A receipt that comes after a restart finds the message, but not one
	// that is too old.
	g := NewGatewayCoordinationStore(database, nil)
	mt, err := g.FindMT(ctx, accepted.SMPPMessageID)
	if err != nil || mt == nil || *mt != (execstate.SMPPMapping{MsgID: m.MessageID, CardID: cardID, Part: 1, Parts: 1}) {
		t.Fatalf("FindMT: %+v %v", mt, err)
	}
	old := accepted
	v7 := uuid.MustParse(msgid.New())
	ms := time.Now().Add(-execstate.MessageLife - time.Hour).UnixMilli()
	for i := range 6 {
		v7[i] = byte(ms >> (40 - 8*i))
	}
	old.MessageID, old.SMPPMessageID = v7.String(), "old-"+m.MessageID
	if err := insertMessageEvents(ctx, database, []pipeline.MessageEvent{old}, zap.NewNop()); err != nil {
		t.Fatal(err)
	}
	if mt, err := g.FindMT(ctx, old.SMPPMessageID); err != nil || mt != nil {
		t.Fatalf("FindMT of an old message: %+v %v", mt, err)
	}
}

// An SMSC that repeats or corrects a receipt adds rows. The message still
// counts once, with its last outcome.
func TestRepeatedReceiptsCountOnce(t *testing.T) {
	database := testdb.DB(t)
	ctx := context.Background()
	q := NewQueryStore(database)
	since := time.Now().Add(-time.Hour)
	before, err := q.MessageMetrics(ctx, since)
	if err != nil {
		t.Fatal(err)
	}
	cardID := uuid.NewString()
	deleteMessages(t, database, cardID)
	m := made(cardID)
	m.CampaignID = uuid.NewString()
	events := []pipeline.MessageEvent{m}
	for i, status := range []string{"UNKNOWN", "DELIVRD", "DELIVRD"} {
		events = append(events, pipeline.MessageEvent{MessageID: m.MessageID, CardID: cardID, CampaignID: m.CampaignID,
			Event: pipeline.EventReceipt, At: m.At.Add(time.Duration(i+1) * time.Second), DLRStatus: status})
	}
	if err := insertMessageEvents(ctx, database, events, zap.NewNop()); err != nil {
		t.Fatal(err)
	}
	after, err := q.MessageMetrics(ctx, since)
	if err != nil || after.Total-before.Total != 1 || after.MT-before.MT != 1 || after.Delivered-before.Delivered != 1 || after.Undelivered != before.Undelivered {
		t.Fatalf("metrics %+v, before %+v, %v", after, before, err)
	}
	id := uuid.MustParse(m.CampaignID)
	points, err := q.CampaignThroughput(ctx, id, since)
	if err != nil || len(points) != 1 || points[0].Sent != 1 || points[0].Delivered != 1 || points[0].Failed != 0 {
		t.Fatalf("throughput %+v %v", points, err)
	}
	if sum, err := q.ErrorSummary(ctx, since, &id); err != nil || len(sum.DLRErrors) != 0 {
		t.Fatalf("errors %+v %v", sum, err)
	}
}

// Unknown is not undelivered: the phone may have the message.
func TestMetricsByOutcome(t *testing.T) {
	database := testdb.DB(t)
	ctx := context.Background()
	q := NewQueryStore(database)
	since := time.Now().Add(-time.Hour)
	before, err := q.MessageMetrics(ctx, since)
	if err != nil {
		t.Fatal(err)
	}
	cardID, campaign := uuid.NewString(), uuid.NewString()
	deleteMessages(t, database, cardID)
	var events []pipeline.MessageEvent
	for _, status := range []string{"DELIVRD", "EXPIRED", pipeline.DLRFailedSubmit, "UNKNOWN", pipeline.DLRUnansweredSubmit, ""} {
		m := made(cardID)
		m.CampaignID = campaign
		events = append(events, m)
		if status != "" {
			events = append(events, pipeline.MessageEvent{MessageID: m.MessageID, CardID: cardID, CampaignID: campaign,
				Event: pipeline.EventReceipt, At: m.At.Add(time.Second), DLRStatus: status})
		}
	}
	if err := insertMessageEvents(ctx, database, events, zap.NewNop()); err != nil {
		t.Fatal(err)
	}
	after, err := q.MessageMetrics(ctx, since)
	if err != nil || after.MT-before.MT != 6 || after.Delivered-before.Delivered != 1 || after.Undelivered-before.Undelivered != 2 || after.Unknown-before.Unknown != 2 {
		t.Fatalf("metrics %+v, before %+v, %v", after, before, err)
	}
	points, err := q.CampaignThroughput(ctx, uuid.MustParse(campaign), since)
	var sum store.ThroughputPoint
	for _, p := range points { // the hour can change meanwhile
		sum.Sent, sum.Delivered, sum.Failed, sum.Unknown = sum.Sent+p.Sent, sum.Delivered+p.Delivered, sum.Failed+p.Failed, sum.Unknown+p.Unknown
	}
	if err != nil || sum != (store.ThroughputPoint{Sent: 6, Delivered: 1, Failed: 2, Unknown: 2}) {
		t.Fatalf("throughput %+v %v", points, err)
	}
}

// An event that is waited for is committed at once, with what is queued
// before it; the flush interval does not matter.
func TestMessageWriterDurable(t *testing.T) {
	database := testdb.DB(t)
	cardID := uuid.NewString()
	deleteMessages(t, database, cardID)
	ch := make(chan pipeline.MessageEvent, 10)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go RunMessageWriter(ctx, ch, database, MessageWriterConfig{MaxBatch: 100, FlushInterval: time.Hour}, zap.NewNop())
	logs := pipeline.NewLogProducer(pipeline.MessageLogShards{ch}, false)
	m := made(cardID)
	if err := logs.Publish(ctx, m); err != nil {
		t.Fatal(err)
	}
	wctx, wcancel := context.WithTimeout(ctx, 5*time.Second)
	defer wcancel()
	if err := logs.PublishDurable(wctx, pipeline.MessageEvent{MessageID: m.MessageID, CardID: cardID, Event: pipeline.EventAnswer,
		At: time.Now(), Status: "processed", PoR: &pipeline.PoR{OK: true}}); err != nil {
		t.Fatal(err)
	}
	got, err := NewQueryStore(database).GetMessage(ctx, uuid.MustParse(m.MessageID))
	if err != nil || got == nil || got.Status != "processed" || len(got.PoR) == 0 {
		t.Fatalf("after the durable event: %+v %v", got, err)
	}
}

// Events that cannot be stored are tried again at the next flushes; who waits
// gets the error at once.
func TestMessageWriterRetries(t *testing.T) {
	database := testdb.DB(t)
	cardID := uuid.NewString()
	deleteMessages(t, database, cardID)
	if err := database.Exec(`ALTER TABLE message_events RENAME TO message_events_hidden`).Error; err != nil {
		t.Fatal(err)
	}
	restored := false
	restore := func() {
		if !restored {
			restored = true
			if err := database.Exec(`ALTER TABLE message_events_hidden RENAME TO message_events`).Error; err != nil {
				t.Error(err)
			}
		}
	}
	defer restore()

	ch := make(chan pipeline.MessageEvent, 10)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		RunMessageWriter(ctx, ch, database, MessageWriterConfig{MaxBatch: 100, FlushInterval: time.Hour}, zap.NewNop())
		close(done)
	}()
	kept := made(cardID)
	ch <- kept
	ack := make(chan error, 1)
	waited := made(cardID)
	waited.Done = ack
	ch <- waited
	if err := <-ack; err == nil {
		t.Fatal("an event was acknowledged without a table")
	}
	restore()
	cancel() // the shutdown flush tries again
	<-done
	var ids []string
	if err := database.Raw(`SELECT message_id::text FROM message_events WHERE card_id = ?`, cardID).Scan(&ids).Error; err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 || ids[0] != kept.MessageID {
		t.Fatalf("stored %v, want only %s", ids, kept.MessageID)
	}
}
