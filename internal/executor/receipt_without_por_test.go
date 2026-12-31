package executor

import (
	"testing"

	"ota-platform/internal/execstate"
	"ota-platform/internal/pipeline"
)

// go-smsc makes a DELIVRD receipt itself when it stopped between the network's
// answer and the receipt. The card has the SMS then, but its PoR, which would
// have come in that receipt (TLV 0x1400), is lost. A command that waits for a
// PoR must not end as completed, and must not be sent under a new counter.
func TestReceiptWithoutPoR(t *testing.T) {
	h := newHarness(t, 3, "camp")
	h.coord.cmds["camp"] = append(h.coord.cmds["camp"], h.coord.cmds["camp"][0])
	h.coord.cmds["camp"][1].Sequence = 2
	h.activate("camp", "card1", 0)
	first := h.packets()
	h.receipt("DELIVRD")
	h.expect("awaiting_por", "")
	if acts := h.activations(); len(acts) != 0 {
		t.Fatalf("went on without the card's answer: %+v", acts)
	}
	for range 2 {
		h.timeoutNow()
		h.resend()
		if again := h.packets(); len(first) != 1 || len(again) != 1 || again[0] != first[0] {
			t.Fatal("the resend is not the same packet")
		}
		h.receipt("DELIVRD")
		h.expect("awaiting_por", "")
	}
	h.timeoutNow()
	h.expect("unknown", "no proof of receipt")
	if st := h.state("camp", "card1"); st.CurrentStep != 1 {
		t.Fatalf("ended at %+v", st)
	}
	if acts := h.activations(); len(acts) != 0 {
		t.Fatalf("sent after the end: %+v", acts)
	}
	for _, r := range h.states.rows {
		if r.Status == "completed" {
			t.Fatalf("completed without an answer: %+v", r)
		}
	}
}

// The card ran the command and refuses the copy, because the counter is the
// same: still nobody knows how the command ended.
func TestReceiptWithoutPoRThenRefusal(t *testing.T) {
	h := newHarness(t, 3, "camp")
	h.activate("camp", "card1", 0)
	h.receipt("DELIVRD")
	h.timeoutNow()
	h.resend()
	h.handle(pipeline.CardEvent{Type: "card.dlr_received", CampaignID: "camp", CardID: "card1",
		MsgID: h.state("camp", "card1").LastMsgID, DLRStatus: "DELIVRD", HasPoR: true, PayloadHex: porUD(0x02, "")})
	h.expect("unknown", "another attempt may have run")
}

// A key rotation goes on with its check: the PUT KEY is not sent again.
func TestReceiptWithoutPoRInAKeyRotation(t *testing.T) {
	h := newHarness(t, 1, "camp")
	rot := &fakeRotator{pending: true}
	h.w.SetKeyRotator(rot)
	h.coord.params["camp"] = &execstate.CampaignParams{MaxRetries: 1, CampaignType: "key_rotation", ToKVN: 4}
	h.activate("camp", "card1", 0)
	h.receipt("DELIVRD")
	h.expect("awaiting_por", "")
	h.timeoutNow()
	h.expect("pending", "checking which keys the card has")
	h.resend()
	if st := h.state("camp", "card1"); st.CurrentStep != 2 || len(rot.putKey) != 1 {
		t.Fatalf("step %d, PUT KEY built %v", st.CurrentStep, rot.putKey)
	}
}

// A campaign that waits for no PoR is done with the receipt.
func TestReceiptIsEnoughWithoutPoR(t *testing.T) {
	h := newHarness(t, 3, "camp")
	h.command(noResponse)
	h.activate("camp", "card1", 0)
	h.packets()
	h.receipt("DELIVRD")
	h.expect("completed", "")
	if acts, p := h.activations(), h.packets(); len(acts)+len(p) != 0 {
		t.Fatalf("sent after the end: %+v %v", acts, p)
	}
}
