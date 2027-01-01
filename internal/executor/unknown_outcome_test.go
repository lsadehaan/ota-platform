package executor

import (
	"context"
	"testing"

	"ota-platform/internal/execstate"
	"ota-platform/internal/pipeline"
)

// A resend is the same packet, so a card that checks the counter never runs
// the command twice, whatever happened to the first copy.
func TestResendIsTheSamePacket(t *testing.T) {
	for _, why := range []string{"UNDELIV", "UNKNOWN", pipeline.DLRUnansweredSubmit, "timeout"} {
		t.Run(why, func(t *testing.T) {
			h := newHarness(t, 2, "camp")
			h.command(noResponse)
			h.activate("camp", "card1", 0)
			first := h.packets()
			if why == "timeout" {
				h.timeoutNow()
			} else {
				h.receipt(why)
			}
			h.resend()
			second := h.packets()
			if len(first) != 1 || len(second) != 1 || first[0] != second[0] {
				t.Fatalf("resent another packet:\n%v\n%v", first, second)
			}
		})
	}
}

// After an unknown outcome the card's answer can still come: no resend until
// the response timeout.
func TestUnknownWaitsForTheAnswer(t *testing.T) {
	h := newHarness(t, 3, "camp")
	h.activate("camp", "card1", 0)
	h.receipt("UNKNOWN")
	h.expect("awaiting_por", "waiting for the card's answer")
	if acts := h.activations(); len(acts) != 0 {
		t.Fatalf("resent: %+v", acts)
	}
	h.mo(porUD(0x00, "019000"))
	h.expect("completed", "")
}

// The answer to the first copy settles the step although a resend is under
// way; the card then refuses the second copy, and that answer is stale.
func TestAnswerToEarlierAttempt(t *testing.T) {
	h := newHarness(t, 3, "camp")
	h.coord.cmds["camp"] = append(h.coord.cmds["camp"], h.coord.cmds["camp"][0])
	h.coord.cmds["camp"][1].Sequence = 2
	h.activate("camp", "card1", 0)
	mt1 := h.state("camp", "card1").LastMsgID
	h.timeoutNow()
	h.resend()
	h.handle(pipeline.CardEvent{Type: "card.dlr_received", CampaignID: "camp", CardID: "card1", MsgID: mt1,
		DLRStatus: "DELIVRD", HasPoR: true, PayloadHex: porUD(0x00, "019000")})
	h.resend() // step 2
	if st := h.state("camp", "card1"); st.CurrentStep != 2 || st.Status != "awaiting_dlr" || st.Counter != 2 || len(st.MayHaveRun) != 0 {
		t.Fatalf("after the first copy's PoR: %+v", st)
	}
	h.mo(porUD(0x02, ""))
	h.expect("awaiting_dlr", "")
	h.mo(porUDFor(2, 0x00, "019000"))
	h.expect("completed", "")
}

// The card's answer can come while the resend is still on its way through the
// engine: it settles the step, and the old resend is dropped.
func TestAnswerBeforeTheResend(t *testing.T) {
	h := newHarness(t, 3, "camp")
	h.coord.cmds["camp"] = append(h.coord.cmds["camp"], h.coord.cmds["camp"][0])
	h.coord.cmds["camp"][1].Sequence = 2
	h.activate("camp", "card1", 0)
	h.packets()
	h.timeoutNow()
	old := h.activations()
	h.mo(porUDFor(9, 0x00, "019000"))
	h.expect("pending", "")
	h.mo(porUD(0x00, "019000"))
	if st := h.state("camp", "card1"); st.CurrentStep != 2 || st.Status != "pending" {
		t.Fatalf("after the answer: %+v", st)
	}
	next := h.activations()
	h.handle(old[0])
	if p := h.packets(); len(p) != 0 {
		t.Fatal("sent step 1 again")
	}
	h.handle(next[0])
	if p := h.packets(); len(p) != 1 {
		t.Fatalf("step 2: %d packets", len(p))
	}
}

// A refusal of the resend says nothing about the first attempt. It decides
// only if that one is known not to have arrived.
func TestResendRefused(t *testing.T) {
	for _, status := range []byte{0x02, 0x01, 0x04} { // counter low, CC failed, no memory
		h := newHarness(t, 2, "camp")
		h.activate("camp", "card1", 0)
		h.timeoutNow()
		h.resend()
		h.mo(porUD(status, ""))
		h.expect("unknown", "another attempt may have run")

		h = newHarness(t, 2, "camp")
		h.activate("camp", "card1", 0)
		h.receipt("UNDELIV")
		h.resend()
		h.receipt("DELIVRD")
		h.mo(porUD(status, ""))
		h.expect("failed", "the card refused the command")

		// The refusal comes in the resend's delivery receipt.
		h = newHarness(t, 2, "camp")
		h.command(noResponse)
		h.activate("camp", "card1", 0)
		h.receipt("UNKNOWN")
		h.resend()
		h.handle(pipeline.CardEvent{Type: "card.dlr_received", CampaignID: "camp", CardID: "card1",
			MsgID: h.state("camp", "card1").LastMsgID, DLRStatus: "DELIVRD", HasPoR: true, PayloadHex: porUD(status, "")})
		h.expect("unknown", "another attempt may have run")
	}
}

// The refusal of the only attempt that was sent is certain, also when it comes
// after the timeout.
func TestRefusedBeforeTheResend(t *testing.T) {
	h := newHarness(t, 3, "camp")
	h.activate("camp", "card1", 0)
	h.timeoutNow()
	h.mo(porUD(0x04, "")) // no memory
	h.expect("failed", "the card refused the command")

	// Two attempts may have arrived: one refusal settles nothing.
	h = newHarness(t, 3, "camp")
	h.activate("camp", "card1", 0)
	h.timeoutNow()
	h.resend()
	h.timeoutNow()
	h.mo(porUD(0x04, ""))
	h.expect("unknown", "another attempt may have run")
}

// A late report that an attempt did not arrive settles that attempt.
func TestLateFailureReport(t *testing.T) {
	h := newHarness(t, 2, "camp")
	h.activate("camp", "card1", 0)
	mt1 := h.state("camp", "card1").LastMsgID
	late := func(status string) {
		h.handle(pipeline.CardEvent{Type: "card.dlr_received", CampaignID: "camp", CardID: "card1", MsgID: mt1, DLRStatus: status})
	}
	h.timeoutNow()
	late("UNKNOWN")
	if st := h.state("camp", "card1"); len(st.MayHaveRun) != 1 {
		t.Fatalf("after an unknown outcome: %+v", st)
	}
	h.resend()
	late("UNDELIV")
	h.expect("awaiting_dlr", "")
	h.receipt("UNDELIV")
	h.expect("failed", "not delivered (UNDELIV)")
}

// Without a counter check a second copy could run the command again: no
// resend after an unknown outcome, but still after a known failure.
func TestNoResendWithoutCounterCheck(t *testing.T) {
	h := newHarness(t, 3, "camp")
	h.command(noCheck)
	h.command(noResponse)
	h.activate("camp", "card1", 0)
	h.receipt("UNDELIV")
	h.resend()
	h.receipt("UNKNOWN")
	h.expect("unknown", "does not check the counter")
	if acts := h.activations(); len(acts) != 0 {
		t.Fatalf("resent: %+v", acts)
	}

	h = newHarness(t, 3, "camp")
	h.command(noCheck)
	h.activate("camp", "card1", 0)
	h.receipt("DELIVRD")
	h.timeoutNow()
	h.expect("unknown", "no proof of receipt")
}

// Once an attempt may have arrived, later failures do not make the card
// failed; the card's own answer does.
func TestUnknownIsRemembered(t *testing.T) {
	h := newHarness(t, 2, "camp")
	h.activate("camp", "card1", 0)
	h.timeoutNow()
	h.resend()
	h.receipt("UNDELIV")
	h.expect("unknown", "not delivered (UNDELIV)")

	h = newHarness(t, 2, "camp")
	h.activate("camp", "card1", 0)
	h.timeoutNow()
	h.resend()
	h.mo(porUD(0x00, "016a82"))
	h.expect("failed", "6A82")
}

// The engine keeps the packet's counter while the card waits for its turn.
func TestQueuedResendKeepsCounter(t *testing.T) {
	h := newHarness(t, 2, "camp", "other")
	h.activate("camp", "card1", 0)
	first := h.packets()
	h.timeoutNow()
	h.leases.holder["card1"] = "other"
	h.resend()
	h.expect("queued", "waiting for campaign other")
	delete(h.leases.holder, "card1")
	h.activate("camp", "card1", 1)
	if second := h.packets(); len(second) != 1 || second[0] != first[0] {
		t.Fatal("another packet after the queue")
	}
	if st := h.state("camp", "card1"); len(st.MayHaveRun) != 1 {
		t.Fatal("forgot that the first attempt may have arrived")
	}
}

// A card without counters answers with counter 0; that answer counts.
func TestAnswerWithoutCounter(t *testing.T) {
	h := newHarness(t, 1, "camp")
	h.command(noCheck)
	h.command(func(c *execstate.CampaignCommandCache) { c.CounterMode = "NO_COUNTER" })
	h.activate("camp", "card1", 0)
	h.receipt("DELIVRD")
	h.mo(porUDFor(0, 0x00, "019000"))
	h.expect("completed", "")
}

// An answer that cannot be decoded does not say that the command failed.
func TestUndecodableAnswer(t *testing.T) {
	h := newHarness(t, 1, "camp")
	h.activate("camp", "card1", 0)
	h.mo("0271000005")
	h.expect("unknown", "could not be decoded")
}

// An SCP81 trigger changes nothing on the card: a resend is a new trigger, and
// a card that never connects is failed. While it waits for the next trigger it
// has no place, also in a paused campaign.
func TestSCP81Trigger(t *testing.T) {
	h := newHarness(t, 2, "camp")
	h.command(noResponse)
	h.coord.params["camp"].CampaignType = "scp81"
	scp := &fakeSCP81{}
	h.w.SetSCP81(scp)
	h.activate("camp", "card1", 0)
	first := h.packets()
	h.receipt("UNKNOWN")
	h.expect("awaiting_session", "")
	if !scp.place {
		t.Fatal("no place while its session is awaited")
	}
	h.coord.status["camp"] = "paused"
	h.timeoutNow()
	if scp.place {
		t.Fatal("it kept its place after the timeout")
	}
	h.coord.status["camp"] = "running"
	scp.full = true
	h.resend()
	h.expect("pending", "")
	if len(h.packets()) != 0 || scp.waiting != 1 {
		t.Fatal("it did not wait for a place")
	}
	scp.full = false
	h.activate("camp", "card1", 1)
	if second := h.packets(); len(second) != 1 || second[0] == first[0] {
		t.Fatal("the old trigger was sent again")
	}
	h.timeoutNow()
	h.expect("failed", "no delivery report")
	if scp.place {
		t.Fatal("a failed card kept its place")
	}
}

type fakeSCP81 struct {
	full, place bool
	waiting     int
}

func (f *fakeSCP81) Admit(pipeline.CardEvent) (func(), bool) {
	if f.full {
		f.waiting++
		return nil, false
	}
	return func() {}, true
}

func (f *fakeSCP81) PrepareTrigger(context.Context, string, string, string, int) ([]byte, error) {
	f.place = true
	return []byte{0x81, 0x00}, nil
}
func (f *fakeSCP81) Release(string, string) { f.place = false }
