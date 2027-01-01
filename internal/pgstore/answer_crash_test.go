package pgstore

import (
	"context"
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"ota-platform/internal/db"
	"ota-platform/internal/pipeline"
	"ota-platform/internal/testdb"
)

// The engine dies between storing the card's answer and storing the card's new
// state. The engine that takes the card over applies the stored answer, and the
// command does not go to the card again: a card that has run it would refuse it
// and end unknown.
func TestCrashAfterTheAnswerIsStored(t *testing.T) {
	database := testdb.DB(t)
	ctx := context.Background()
	por := func(status byte, data string) string {
		return fmt.Sprintf("027100%04x0ab00012%010x00%02x%s", 11+len(data)/2, 1, status, data)
	}
	// The same user data in the handset's report: TP-MTI 0 with TP-UDHI, TP-PI
	// says that TP-DCS, TP-UDL and TP-UD follow.
	report := func(ud string) string { return fmt.Sprintf("4006f6%02x%s", len(ud)/2, ud) }
	for _, tc := range []struct {
		name  string
		first []pipeline.CardEvent // to the first engine
		log   []int16              // the events it could still store; nil: all
		want  string
	}{
		{"answer by SMS", []pipeline.CardEvent{{Type: "card.mo_received", PayloadHex: por(0, "019000"), Transport: "mo_sms"}}, nil, "completed"},
		{"refusal by SMS", []pipeline.CardEvent{{Type: "card.mo_received", PayloadHex: por(6, ""), Transport: "mo_sms"}}, nil, "failed"},
		{"answer in the receipt", []pipeline.CardEvent{{Type: "card.dlr_received", DLRStatus: "DELIVRD", HasPoR: true,
			PayloadHex: por(0, "019000"), DeliverReportHex: report(por(0, "019000"))}}, nil, "completed"},
		{"only the receipt with the answer in it", []pipeline.CardEvent{{Type: "card.dlr_received", DLRStatus: "DELIVRD", HasPoR: true,
			PayloadHex: por(0, "019000"), DeliverReportHex: report(por(0, "019000"))}}, []int16{pipeline.EventReceipt}, "completed"},
		{"receipt, then the answer by SMS", []pipeline.CardEvent{{Type: "card.dlr_received", DLRStatus: "DELIVRD"},
			{Type: "card.mo_received", PayloadHex: por(0, "019000"), Transport: "mo_sms"}}, nil, "completed"},
		{"not delivered", []pipeline.CardEvent{{Type: "card.dlr_received", DLRStatus: "UNDELIV"}}, nil, "pending"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			campaignID, cardID, appID := uuid.NewString(), uuid.NewString(), uuid.NewString()
			exec := func(sql string, args ...any) {
				t.Helper()
				if err := database.Exec(sql, args...).Error; err != nil {
					t.Fatal(err)
				}
			}
			exec(`INSERT INTO campaigns (id, name, status, started_at) VALUES (?, 'crash-test', 'running', now())`, campaignID)
			t.Cleanup(func() {
				database.Exec(`DELETE FROM message_events WHERE card_id = ?`, cardID)
				database.Exec(`DELETE FROM card_states WHERE campaign_id = ?`, campaignID)
				database.Exec(`DELETE FROM card_counters WHERE card_id = ?`, cardID)
				database.Exec(`DELETE FROM campaigns WHERE id = ?`, campaignID)
			})
			exec(`INSERT INTO card_states (card_group, card_id, campaign_id, status, current_step, retry_count, transition_seq, updated_at)
				VALUES (card_group(?), ?, ?, 'pending', 1, 0, 0, now())`, cardID, cardID, campaignID)
			testdb.Totals(t, database, campaignID)

			log := &storedLog{t: t, only: tc.log, store: func(ev pipeline.MessageEvent) error {
				return insertMessageEvents(ctx, database, []pipeline.MessageEvent{ev}, zap.NewNop())
			}}
			sms := &crashSMS{t: t, db: database}
			first := startEngine(t, database, sms, log, campaignID, appID)
			first.handle(t, pipeline.CardEvent{Type: "card.activate", CampaignID: campaignID, CardID: cardID, Step: 1})
			sent, err := first.owner.GetCardState(ctx, campaignID, cardID)
			if err != nil || sent == nil {
				t.Fatalf("state %v, error %v", sent, err)
			}
			for _, ev := range tc.first {
				ev.CampaignID, ev.CardID = campaignID, cardID
				if ev.Type == "card.dlr_received" {
					ev.MsgID = sent.LastMsgID
				}
				first.handle(t, ev)
			}
			// It dies: its state writer never wrote what the answer meant.
			var row db.CardExecutionState
			if err := database.Where("campaign_id = ? AND card_id = ?", campaignID, cardID).Order("transition_seq DESC").First(&row).Error; err != nil {
				t.Fatal(err)
			}
			if row.Status != "awaiting_dlr" {
				t.Fatalf("the database has the card %s, want awaiting_dlr: this is not the crash of the test", row.Status)
			}

			second := startEngine(t, database, sms, log, campaignID, appID)
			sweep, stop := context.WithCancel(ctx)
			go second.w.RunSweeper(sweep, 10*time.Millisecond)
			defer stop()
			var evs []pipeline.CardEvent
			for end := time.Now().Add(5 * time.Second); len(evs) == 0 && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
				evs = second.events.take()
			}
			stop()
			if len(evs) == 0 {
				t.Fatal("the second engine does nothing with the stored answer")
			}
			second.handle(t, evs[0])
			// A timeout and a resend that come after it find the card done.
			second.handle(t, pipeline.CardEvent{Type: "card.response_timeout", CampaignID: campaignID, CardID: cardID, MsgID: sent.LastMsgID, Awaiting: sent.Status})
			got, err := second.owner.GetCardState(ctx, campaignID, cardID)
			if err != nil || got == nil || got.Status != tc.want {
				t.Fatalf("the card is %+v (error %v), want %s", got, err, tc.want)
			}
			if tc.want == "pending" && len(got.MayHaveRun) > 0 {
				t.Fatalf("the SMS did not reach the card, but the card shows that it may have: %v", got.MayHaveRun)
			}
			if n := len(sms.sent); n != 1 {
				t.Fatalf("%d SMS to the card, want 1", n)
			}
		})
	}
}

// storedLog is a message log that stores each event at once, if it is one of only.
type storedLog struct {
	t     *testing.T
	only  []int16
	store func(pipeline.MessageEvent) error
}

func (l *storedLog) Publish(ctx context.Context, m any) error {
	return l.PublishDurable(ctx, m.(pipeline.MessageEvent))
}

func (l *storedLog) PublishDurable(_ context.Context, ev pipeline.MessageEvent) error {
	for _, e := range l.only {
		if e != ev.Event {
			return nil
		}
	}
	if err := l.store(ev); err != nil {
		l.t.Errorf("store the message event: %v", err)
	}
	return nil
}
func (l *storedLog) Close() error { return nil }

// What is read for a taken card: the key set that secured the command goes with
// its answer, and a trigger that was answered well is not answered again.
func TestStoredAnswersOfACard(t *testing.T) {
	database := testdb.DB(t)
	ctx := context.Background()
	f := newCardFixture(t)
	camp, card := uuid.NewString(), uuid.NewString()
	t.Cleanup(func() { database.Exec(`DELETE FROM message_events WHERE card_id = ?`, card) })
	mt := made(card)
	mt.CampaignID = camp
	mt.SecuredPayload = []byte{0, 30, 0x15, 0x16, 0x39, 0x42, 0x42, 0xb0, 0, 0x12}
	answer := pipeline.MessageEvent{MessageID: mt.MessageID, CardID: card, CampaignID: camp, Event: pipeline.EventAnswer, At: time.Now().UTC(),
		PoR: &pipeline.PoR{OK: true, Counter: "0000000001"}}
	receipt := pipeline.MessageEvent{MessageID: mt.MessageID, CardID: card, CampaignID: camp, Event: pipeline.EventReceipt, At: time.Now().UTC(), DLRStatus: "DELIVRD"}
	if err := insertMessageEvents(ctx, f.db, []pipeline.MessageEvent{mt, receipt, answer}, zap.NewNop()); err != nil {
		t.Fatal(err)
	}
	for status, want := range map[string]int{"awaiting_dlr": 1, "awaiting_por": 1, "pending": 1, "awaiting_session": 0, "in_session": 0} {
		o := NewOwner(database, "test", zap.NewNop())
		r := loadedCard{id: uuid.MustParse(card)}
		r.state.Status, r.state.Counter, r.state.LastMsgID = status, 1, mt.MessageID
		got, err := o.readStored(ctx, &ownedCampaign{key: camp}, []loadedCard{r})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != want || want == 1 && (got[0].Type != "card.stored_answer" || got[0].KVN != 4 || got[0].PoR == nil || !got[0].PoR.OK) {
			t.Errorf("%s: %+v, want %d", status, got, want)
		}
	}

	// No answer yet, but the second receipt brought the PoR.
	second := made(card)
	second.CampaignID = camp
	at := time.Now().UTC()
	plain := pipeline.MessageEvent{MessageID: second.MessageID, CardID: card, CampaignID: camp, Event: pipeline.EventReceipt, At: at, DLRStatus: "DELIVRD"}
	withPoR := plain
	withPoR.At = at.Add(time.Second)
	withPoR.DeliverReport, _ = hex.DecodeString("4006f610" + "027100000b0ab0001200000000010000")
	if err := insertMessageEvents(ctx, f.db, []pipeline.MessageEvent{second, plain, withPoR}, zap.NewNop()); err != nil {
		t.Fatal(err)
	}
	r := loadedCard{id: uuid.MustParse(card)}
	r.state.Status, r.state.Counter, r.state.LastMsgID = "awaiting_dlr", 1, second.MessageID
	got, err := NewOwner(database, "test", zap.NewNop()).readStored(ctx, &ownedCampaign{key: camp}, []loadedCard{r})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].HasPoR || !got[1].HasPoR {
		t.Errorf("receipts %+v", got)
	}
}
