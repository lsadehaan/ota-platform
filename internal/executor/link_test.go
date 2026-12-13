package executor

import (
	"testing"
	"time"

	"ota-platform/internal/pipeline"
)

// With sending switched off an activation waits: no SMS, the card untouched,
// the event back in the queue; switched on, it sends.
func TestActivationWaitsWhileSendingIsOff(t *testing.T) {
	h := newHarness(t, 1, "camp")
	gate := pipeline.NewLinkGate()
	h.w.SetLinkGate(gate)
	gate.Set(true)

	start := time.Now()
	h.activate("camp", "card1", 0)
	if n := len(h.sms.take()); n != 0 {
		t.Fatalf("%d SMS sent while sending is off", n)
	}
	due := h.events.dueTimes()
	if len(due) != 1 || due[0].Sub(start) < linkRecheck-100*time.Millisecond {
		t.Fatalf("held activation due at %v, want one about %v later", due, linkRecheck)
	}
	if st, _ := h.coord.GetCardState(t.Context(), "camp", "card1"); st != nil && st.Status != "pending" {
		t.Fatalf("card state changed while held: %+v", st)
	}

	gate.Set(false)
	h.events.take()
	h.activate("camp", "card1", 0)
	if n := len(h.sms.take()); n != 1 {
		t.Fatalf("%d SMS sent once sending is on, want 1", n)
	}
}
