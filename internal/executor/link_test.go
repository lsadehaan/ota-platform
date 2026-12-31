package executor

import (
	"fmt"
	"testing"
	"time"

	"ota-platform/internal/pipeline"
)

// An SMS that did not leave because there is no link costs no attempt, however
// often it happens. Pausing, aborting and the send window work as for any
// pending card.
func TestCardWaitsWithoutALink(t *testing.T) {
	h := newHarness(t, 1, "camp")
	gate := pipeline.NewLinkGate()
	h.w.SetLinkGate(gate)
	h.w.refusedFor = 0 // the limit for back-pressure does not count here
	h.activate("camp", "card1", 0)
	first := h.packets()
	noLink := func() {
		h.handle(pipeline.CardEvent{Type: "card.dlr_received", CampaignID: "camp", CardID: "card1", MsgID: h.state("camp", "card1").LastMsgID,
			DLRStatus: pipeline.DLRFailedSubmit, NoLink: true})
	}
	for range 5 {
		noLink()
		h.expect("pending", "there is no link to the SMSC; trying again")
		if st := h.state("camp", "card1"); st.RetryCount != 0 || len(st.MayHaveRun) > 0 {
			t.Fatalf("attempt %d, may have run %v", st.RetryCount+1, st.MayHaveRun)
		}
		h.resend()
		if again := h.packets(); len(again) != 1 || again[0] != first[0] {
			t.Fatal("not the same packet again")
		}
	}
	noLink()

	// No link: the activation waits, whatever the campaign does. When the link
	// is back it does what the campaign says then.
	next := func() pipeline.CardEvent {
		acts := h.activations()
		if len(acts) != 1 {
			t.Fatalf("%d activations wait, want 1", len(acts))
		}
		return acts[0]
	}
	gate.SetLink(false)
	h.handle(next())
	waiting := next()
	gate.SetLink(true)
	h.handle(waiting) // takes a new place in the rate
	waiting = next()
	for _, status := range []string{"paused", "aborted"} {
		h.coord.status["camp"] = status
		h.handle(waiting)
		if n := len(h.packets()); n != 0 {
			t.Fatalf("%d SMS of a campaign that is %s", n, status)
		}
	}
	h.coord.status["camp"] = "running"
	windows := pipeline.NewSendWindows()
	past := time.Now().UTC().Add(-3 * time.Hour)
	w, err := pipeline.ParseSendWindow([]byte(fmt.Sprintf(`{"start":"%s","end":"%s","time_zone":"UTC"}`, past.Format("15:04"), past.Add(time.Hour).Format("15:04"))))
	if err != nil {
		t.Fatal(err)
	}
	windows.Set("camp", w)
	h.w.SetSendWindows(windows)
	h.handle(waiting)
	if n := len(h.packets()); n != 0 {
		t.Fatalf("%d SMS outside the send window", n)
	}
	windows.Set("camp", nil)
	h.handle(next())
	h.handle(next())
	if n := len(h.packets()); n != 1 {
		t.Fatalf("%d SMS with the link back, want 1", n)
	}
}

// Many cards that waited for the link do not leave at once when it is back:
// each gets a place in the campaign's rate.
func TestHeldCardsKeepTheRate(t *testing.T) {
	h := newHarness(t, 1, "camp")
	perSec := 1
	h.coord.params["camp"].ThrottleSMSPerSec = &perSec
	gate := pipeline.NewLinkGate()
	h.w.SetLinkGate(gate)
	gate.SetLink(false)
	for range 5 {
		h.activate("camp", "card1", 0)
	}
	held := h.activations()
	gate.SetLink(true)
	h.coord.status["camp"] = "paused"
	for _, ev := range held {
		h.handle(ev)
	}
	if n := h.w.throttle.Queued(); n != 0 {
		t.Errorf("%d cards of a paused campaign took a place", n)
	}
	h.coord.status["camp"] = "running"
	for _, ev := range held {
		h.handle(ev)
	}
	if n := len(h.packets()); n != 0 || len(held) != 5 {
		t.Fatalf("%d SMS without a place in the rate, %d held", n, len(held))
	}
	if n := h.w.throttle.Queued(); n < 4 {
		t.Errorf("%d wait for their place, want 4", n)
	}
}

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
