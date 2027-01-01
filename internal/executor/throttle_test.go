package executor

import (
	"slices"
	"testing"
	"time"

	"ota-platform/internal/execstate"
	"ota-platform/internal/pipeline"
)

// The resends of a throttled campaign wait for the campaign's next slots;
// no card is failed for the throttle. Before, an activation the throttle
// refused got a retry goroutine, and beyond 10,000 of them the card failed
// with "engine overloaded (throttle)".
func TestThrottledResendsAreDelayedNotFailed(t *testing.T) {
	t.Run("no receipt", func(t *testing.T) {
		throttledResends(t, 1, 0, pipeline.CardEvent{Type: "card.response_timeout", Awaiting: "awaiting_dlr"})
	})
	// the wait after a refusal comes on top of the slots: the cards do not all come at its end
	t.Run("the SMSC refuses", func(t *testing.T) {
		throttledResends(t, 0, time.Second, pipeline.CardEvent{Type: "card.dlr_received", DLRStatus: pipeline.DLRFailedSubmit, Backpressure: true})
	})
}

func throttledResends(t *testing.T, attempts int, wait time.Duration, ev pipeline.CardEvent) {
	h := newHarness(t, 3, "camp")
	perSec := 2
	h.coord.params["camp"] = &execstate.CampaignParams{MaxRetries: 3, ThrottleSMSPerSec: &perSec}
	cards := []string{"card1", "card2", "card3", "card4"}
	for _, card := range cards {
		h.activate("camp", card, 0)
	}
	h.sms.take()
	h.events.take()

	start := time.Now()
	for _, card := range cards {
		ev := ev
		ev.CampaignID, ev.CardID, ev.MsgID = "camp", card, h.state("camp", card).LastMsgID
		h.handle(ev)
	}
	for _, card := range cards {
		if st := h.state("camp", card); st.Status != "pending" || st.RetryCount != attempts {
			t.Fatalf("%s: %s attempt %d, want pending for attempt %d", card, st.Status, st.RetryCount+1, attempts+1)
		}
	}
	due := h.events.dueTimes()
	if len(due) != len(cards) {
		t.Fatalf("%d activations queued, want %d", len(due), len(cards))
	}
	slices.SortFunc(due, func(a, b time.Time) int { return a.Compare(b) })
	// 2/s with a burst of 1: slots at 0, 0.5, 1 and 1.5 s.
	if d := due[3].Sub(start) - wait; d < 1400*time.Millisecond || d > 2*time.Second {
		t.Fatalf("last resend due after %v, want about %v", d+wait, wait+1500*time.Millisecond)
	}
	if d := due[3].Sub(due[0]); d < 1400*time.Millisecond {
		t.Fatalf("four resends within %v at 2 per second", d)
	}
}
