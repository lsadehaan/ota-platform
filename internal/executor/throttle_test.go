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
		h.handle(pipeline.CardEvent{Type: "card.response_timeout", CampaignID: "camp", CardID: card,
			MsgID: h.state("camp", card).LastMsgID})
	}
	for _, card := range cards {
		if st := h.state("camp", card); st.Status != "pending" || st.RetryCount != 1 {
			t.Fatalf("%s: %s attempt %d, want pending for the second attempt", card, st.Status, st.RetryCount+1)
		}
	}
	due := h.events.dueTimes()
	if len(due) != len(cards) {
		t.Fatalf("%d activations queued, want %d", len(due), len(cards))
	}
	slices.SortFunc(due, func(a, b time.Time) int { return a.Compare(b) })
	// 2/s with a burst of 1: slots at 0, 0.5, 1 and 1.5 s.
	if d := due[3].Sub(start); d < 1400*time.Millisecond || d > 2*time.Second {
		t.Fatalf("last resend due after %v, want about 1.5s", d)
	}
}
