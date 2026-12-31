package executor

import (
	"strings"
	"testing"
	"time"

	"ota-platform/internal/pipeline"
)

// refuse tells the worker that the SMSC does not take the card's SMS at the moment.
func (h *harness) refuse() {
	h.handle(pipeline.CardEvent{Type: "card.dlr_received", CampaignID: "camp", CardID: "card1",
		MsgID: h.state("camp", "card1").LastMsgID, DLRStatus: pipeline.DLRFailedSubmit, Backpressure: true,
		ErrorCode: "part 1: submit_sm failed with status 0x00000008"})
}

// While the SMSC refuses SMS for now, for example because it stops, a card waits
// longer and longer and keeps its attempts. Before, it used them all up at once.
func TestCardWaitsWhileTheSMSCRefuses(t *testing.T) {
	h := newHarness(t, 2, "camp")
	h.activate("camp", "card1", 0)
	h.events.take()
	first := h.packets()
	for i, wait := range []time.Duration{1, 2, 4, 8, 16, 30, 30} {
		start := time.Now()
		h.refuse()
		st := h.state("camp", "card1")
		if st.Status != "pending" || st.RetryCount != 0 {
			t.Fatalf("refusal %d: %s, attempt %d, want pending and the first", i+1, st.Status, st.RetryCount+1)
		}
		due := h.events.dueTimes()
		if len(due) != 1 {
			t.Fatalf("refusal %d: %d activations queued", i+1, len(due))
		}
		if d := due[0].Sub(start); d < wait*time.Second || d > wait*time.Second+500*time.Millisecond {
			t.Fatalf("refusal %d: next try after %v, want %d s", i+1, d, wait)
		}
		h.resend()
		if again := h.packets(); len(again) != 1 || again[0] != first[0] {
			t.Fatalf("refusal %d: not the same packet again", i+1)
		}
	}

	// The limit: then it is an attempt like any other.
	h.w.refusedFor = 0
	h.refuse()
	if st := h.state("camp", "card1"); st.Status != "pending" || st.RetryCount != 1 {
		t.Fatalf("after the limit: %s, attempt %d, want pending and the second", st.Status, st.RetryCount+1)
	}
	h.resend()
	h.refuse()
	h.expect("failed", "refused the message")

	if _, ok := h.w.refusals.Load("card1"); ok {
		t.Fatal("the refusal of a card that has ended is still remembered")
	}
}

// Another campaign or step of the card starts with a short wait again.
func TestRefusalIsPerStep(t *testing.T) {
	h := newHarness(t, 2, "camp")
	for i, step := range []int{1, 1, 2, 2, 3} {
		wait, ok := h.w.refusedWait("camp", "card1", step)
		if want := []time.Duration{1, 2, 1, 2, 1}[i] * time.Second; !ok || wait != want {
			t.Fatalf("step %d: %v %v, want %v", step, wait, ok, want)
		}
	}
	h.w.ForgetCards(func(cardID string) bool { return strings.HasPrefix(cardID, "card") })
	if _, ok := h.w.refusals.Load("card1"); ok {
		t.Fatal("still remembered after another engine took the card")
	}
}
