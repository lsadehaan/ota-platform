package executor

import (
	"testing"

	"ota-platform/internal/execstate"
	"ota-platform/internal/pipeline"
)

// What an earlier engine stored of a card's answer is applied before the event
// that finds it, whichever that is: the card does not get the command again.
func TestStoredAnswerComesFirst(t *testing.T) {
	good := &pipeline.PoR{OK: true, Counter: "0000000001", LastSW: "9000", Transport: "mo_sms"}
	refused := &pipeline.PoR{StatusCode: 6, Counter: "0000000001", Transport: "mo_sms"}
	replay := &pipeline.PoR{StatusCode: 2, Counter: "0000000001", Transport: "deliver_report"}
	next := []string{"card.stored", "card.response_timeout", "card.activate"}
	for _, tc := range []struct {
		name    string
		por     *pipeline.PoR
		errText string
		final   string
		last    string
	}{
		{"ok", good, "", "completed", ""},
		{"refused", refused, "the card refused the command", "failed", "the card refused the command"},
		{"undecodable", nil, "the answer could not be decoded", "unknown", "could not be decoded"},
		{"refused as a copy", replay, "counter too low", "failed", "counter too low"},
	} {
		for _, trigger := range next {
			t.Run(tc.name+" "+trigger, func(t *testing.T) {
				h := newHarness(t, 3, "camp")
				h.activate("camp", "card1", 0)
				mt := h.state("camp", "card1").LastMsgID
				h.packets()
				h.leases.stored = map[string][]pipeline.CardEvent{"card1": {{Type: "card.stored_answer", Stored: true,
					CampaignID: "camp", CardID: "card1", MsgID: mt, PoR: tc.por, ErrorCode: tc.errText}}}
				h.handle(pipeline.CardEvent{Type: trigger, CampaignID: "camp", CardID: "card1", MsgID: mt, Step: 1, RetryCount: 1})
				h.expect(tc.final, tc.last)
				if n := len(h.packets()); n != 0 {
					t.Fatalf("%d SMS after the stored answer", n)
				}
			})
		}
	}
}

// The first attempt was answered, the second was refused as a copy: with the
// answer stored for the first one the card ends completed, not unknown.
func TestStoredAnswerToAnEarlierAttempt(t *testing.T) {
	h := newHarness(t, 3, "camp")
	h.activate("camp", "card1", 0)
	first := h.state("camp", "card1").LastMsgID
	h.timeoutNow()
	stored := pipeline.CardEvent{Type: "card.stored_answer", Stored: true, CampaignID: "camp", CardID: "card1", MsgID: first,
		PoR: &pipeline.PoR{OK: true, Counter: "0000000001", Transport: "deliver_report"}}
	h.leases.stored = map[string][]pipeline.CardEvent{"card1": {stored}}
	h.resend()
	h.expect("completed", "")

	// The answer to a command of an earlier step does not count.
	h = newHarness(t, 3, "camp")
	h.activate("camp", "card1", 0)
	st := h.state("camp", "card1")
	stored.MsgID, stored.PoR = st.LastMsgID, &pipeline.PoR{OK: true, Counter: "0000000001"}
	st.Status, st.Counter, st.CurrentStep = "pending", 0, 1
	_ = h.coord.SetCardState(t.Context(), "camp", "card1", st)
	h.leases.stored = map[string][]pipeline.CardEvent{"card1": {stored}}
	h.handle(pipeline.CardEvent{Type: "card.stored", CardID: "card1"})
	if s := h.state("camp", "card1").Status; s != "pending" {
		t.Fatalf("status %s, want pending", s)
	}
}

// Stored receipts: they are not logged again, and the text is the stored one.
func TestStoredReceipt(t *testing.T) {
	for _, tc := range []struct {
		name         string
		ev           pipeline.CardEvent
		noResponse   bool
		status, last string
		retry        int
	}{
		{"delivered, no answer expected", pipeline.CardEvent{DLRStatus: "DELIVRD"}, true, "completed", "", 0},
		{"delivered", pipeline.CardEvent{DLRStatus: "DELIVRD"}, false, "awaiting_por", "", 0},
		{"with the answer", pipeline.CardEvent{DLRStatus: "DELIVRD", HasPoR: true, PayloadHex: porUD(0, "019000")}, false, "completed", "", 0},
		{"not delivered", pipeline.CardEvent{DLRStatus: "UNDELIV", ErrorCode: "not delivered (UNDELIV), error 027"}, false,
			"pending", "not delivered (UNDELIV), error 027; sending again", 1},
		{"refused by the SMSC", pipeline.CardEvent{DLRStatus: pipeline.DLRFailedSubmit, ErrorCode: "the SMSC refused the message", Backpressure: true}, false,
			"pending", "trying again in 1s", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, 3, "camp")
			if tc.noResponse {
				h.coord.cmds["camp"][0].ExpectResponse = false
			}
			h.activate("camp", "card1", 0)
			h.logs.take()
			ev := tc.ev
			ev.Type, ev.Stored, ev.CampaignID, ev.CardID, ev.MsgID = "card.dlr_received", true, "camp", "card1", h.state("camp", "card1").LastMsgID
			h.leases.stored = map[string][]pipeline.CardEvent{"card1": {ev}}
			h.handle(pipeline.CardEvent{Type: "card.stored", CardID: "card1"})
			h.expect(tc.status, tc.last)
			if st := h.state("camp", "card1"); st.RetryCount != tc.retry {
				t.Fatalf("attempt %d, want %d", st.RetryCount, tc.retry)
			}
			for _, m := range h.logs.take() {
				if e := m.(pipeline.MessageEvent); e.Event == pipeline.EventReceipt {
					t.Fatalf("the receipt was logged again: %+v", e)
				}
			}
		})
	}
}

// If the stored answer cannot be applied, everything else about the card waits
// until it can.
func TestStoredAnswerIsTriedAgain(t *testing.T) {
	h := newHarness(t, 3, "camp")
	h.activate("camp", "card1", 0)
	mt := h.state("camp", "card1").LastMsgID
	h.packets()
	h.events.take()
	h.leases.stored = map[string][]pipeline.CardEvent{"card1": {{Type: "card.stored_answer", Stored: true, CampaignID: "camp",
		CardID: "card1", MsgID: mt, PoR: &pipeline.PoR{OK: true, Counter: "0000000001", Transport: "mo_sms"}}}}
	commands := h.coord.cmds["camp"]
	h.coord.cmds["camp"] = []execstate.CampaignCommandCache{} // the campaign cannot be read
	h.w.InvalidateCampaignCache("camp")
	timeout := pipeline.CardEvent{Type: "card.response_timeout", CampaignID: "camp", CardID: "card1", MsgID: mt, Awaiting: "awaiting_dlr"}
	if err := h.w.HandleCardEvent(t.Context(), &timeout); err == nil {
		t.Fatal("no error")
	}
	if st := h.state("camp", "card1").Status; st != "awaiting_dlr" {
		t.Fatalf("status %s, want awaiting_dlr", st)
	}
	queued := h.events.take()
	h.coord.cmds["camp"] = commands
	h.w.InvalidateCampaignCache("camp")
	if len(queued) != 1 {
		t.Fatalf("queued: %+v", queued)
	}
	h.handle(queued[0].(pipeline.CardEvent))
	h.expect("completed", "")
}
