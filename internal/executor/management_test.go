package executor

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	"ota-platform/internal/execstate"
	"ota-platform/internal/pipeline"
)

// Outside the campaign's send window an activation waits: no SMS, the event
// back in the queue for at most 30 seconds; with the window open it sends.
func TestActivationWaitsOutsideSendWindow(t *testing.T) {
	h := newHarness(t, 1, "camp")
	windows := pipeline.NewSendWindows()
	h.w.SetSendWindows(windows)
	at := time.Now().UTC().Add(6 * time.Hour)
	w, err := pipeline.ParseSendWindow([]byte(fmt.Sprintf(`{"start": %q, "end": %q, "time_zone": "UTC"}`,
		at.Format("15:04"), at.Add(time.Minute).Format("15:04"))))
	if err != nil {
		t.Fatal(err)
	}
	windows.Set("camp", w)

	start := time.Now()
	h.activate("camp", "card1", 0)
	if n := len(h.sms.take()); n != 0 {
		t.Fatalf("%d SMS sent outside the window", n)
	}
	due := h.events.dueTimes()
	if len(due) != 1 || due[0].Before(start) || due[0].Sub(start) > 31*time.Second {
		t.Fatalf("held activation due at %v", due)
	}
	if st, _ := h.coord.GetCardState(t.Context(), "camp", "card1"); st != nil && st.Status != "pending" {
		t.Fatalf("card state changed while held: %+v", st)
	}

	windows.Set("camp", nil)
	h.events.take()
	h.activate("camp", "card1", 0)
	if n := len(h.sms.take()); n != 1 {
		t.Fatalf("%d SMS sent with no window, want 1", n)
	}
}

type fakeRotator struct {
	putKey  []string
	confirm [][]byte
	problem string
	pending bool     // the card has the pending key set 04
	log     []string // pending keys read (to send and to read the answer) and what the checks recorded
}

func (f *fakeRotator) PutKey(_ context.Context, cardID string, fromKVN, toKVN byte) ([]byte, error) {
	f.putKey = append(f.putKey, fmt.Sprintf("%s %02x→%02x", cardID, fromKVN, toKVN))
	return hex.DecodeString("80d8038100")
}

func (f *fakeRotator) Confirm(_ context.Context, _ string, _ byte, data []byte) (string, error) {
	f.confirm = append(f.confirm, data)
	return f.problem, nil
}

func (f *fakeRotator) PendingKVN(_ context.Context, _ string, kvn byte) (byte, bool, error) {
	if !f.pending || kvn != 0 && kvn != 4 {
		return 0, false, nil
	}
	return 4, true, nil
}

func (f *fakeRotator) ProbeKeys(_ context.Context, _ string, kvn byte) ([]byte, []byte, error) {
	f.log = append(f.log, fmt.Sprintf("probe keys %02x", kvn))
	k, _ := hex.DecodeString("0f0e0d0c0b0a09080706050403020100") // placeholder test keys
	return k, bytes.Clone(k), nil
}

func (f *fakeRotator) Activate(_ context.Context, _ string, kvn byte, _ string) error {
	f.log = append(f.log, fmt.Sprintf("activate %02x", kvn))
	f.pending = false
	return nil
}

func (f *fakeRotator) KeepCurrent(_ context.Context, _ string, pending bool, _ string) error {
	f.log = append(f.log, fmt.Sprintf("keep current, pending %v", pending))
	return nil
}

func (f *fakeRotator) NeedsAttention(context.Context, string, string) error {
	f.log = append(f.log, "needs attention")
	return nil
}

// A key rotation sends the card's own PUT KEY and completes when the card's
// answer confirms the new keys. An answer that does not confirm them leads
// to a check, not to a failure.
func TestKeyRotationCampaign(t *testing.T) {
	for _, c := range []struct {
		problem string
		step    int
	}{{"", 1}, {"wrong check values", 2}} {
		h := newHarness(t, 1, "camp")
		rot := &fakeRotator{problem: c.problem, pending: true}
		h.w.SetKeyRotator(rot)
		h.coord.params["camp"] = &execstate.CampaignParams{MaxRetries: 1, CampaignType: "key_rotation", ToKVN: 4}

		h.activate("camp", "card1", 0)
		if len(h.packets()) != 1 || fmt.Sprint(rot.putKey) != "[card1 03→04]" {
			t.Fatalf("PUT KEY built %v", rot.putKey)
		}
		mt := h.state("camp", "card1").LastMsgID
		h.handle(pipeline.CardEvent{Type: "card.dlr_received", CampaignID: "camp", CardID: "card1", MsgID: mt,
			DLRStatus: "DELIVRD", HasPoR: true, PayloadHex: porUD(0x00, "019000"+"04112233445566778899")})
		if len(rot.confirm) != 1 || hex.EncodeToString(rot.confirm[0]) != "04112233445566778899" {
			t.Fatalf("confirmed with %x", rot.confirm)
		}
		if c.problem == "" {
			h.expect("completed", "")
			continue
		}
		if st := h.state("camp", "card1"); st.Status != "pending" || st.CurrentStep != c.step {
			t.Fatalf("state %+v", st)
		}
		h.expect("pending", "checking which keys the card has")
	}
}

// porFor answers the card's current step with PoR status and data.
func (h *harness) porFor(status byte, data string) {
	h.t.Helper()
	h.mo(porUDFor(h.state("camp", "card1").Counter, status, data))
}

// When the PUT KEY has no answer, the engine checks the card's keys before
// it changes anything: first with the new keys, then with the current ones.
func TestKeyRotationUnknownOutcome(t *testing.T) {
	for _, c := range []struct {
		name          string
		newKeys, curr byte // PoR status of each check; 0xff: not sent
		status, text  string
		log           string
	}{
		{"new keys work", 0x00, 0xff, "completed", "", "[probe keys 04 probe keys 04 activate 04]"},
		{"current keys work", 0x01, 0x00, "failed", "rotation not applied", "[probe keys 04 probe keys 04 keep current, pending true]"},
		{"neither works", 0x01, 0x01, "failed", "needs attention", "[probe keys 04 probe keys 04 needs attention]"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, 1, "camp")
			rot := &fakeRotator{pending: true}
			h.w.SetKeyRotator(rot)
			h.coord.params["camp"] = &execstate.CampaignParams{MaxRetries: 1, CampaignType: "key_rotation", ToKVN: 4}
			h.activate("camp", "card1", 0)
			h.packets()
			h.timeoutNow() // no answer to the PUT KEY: unknown
			h.expect("pending", "checking which keys the card has")
			if st := h.state("camp", "card1"); st.CurrentStep != 2 {
				t.Fatalf("step %d", st.CurrentStep)
			}
			h.resend()
			if n := len(h.packets()); n != 1 {
				t.Fatalf("%d SMS for the check with the new keys", n)
			}
			h.porFor(c.newKeys, "016a82") // any status word: the keys worked
			if c.curr != 0xff {
				h.expect("pending", "checking the current keys")
				h.resend()
				if n := len(h.packets()); n != 1 {
					t.Fatalf("%d SMS for the check with the current keys", n)
				}
				h.porFor(c.curr, "019000")
			}
			h.expect(c.status, c.text)
			if fmt.Sprint(rot.log) != c.log {
				t.Fatalf("recorded %v", rot.log)
			}
		})
	}
}

// A key check of a card without new keys goes straight to its current keys.
func TestKeyCheckCampaign(t *testing.T) {
	h := newHarness(t, 1, "camp")
	rot := &fakeRotator{}
	h.w.SetKeyRotator(rot)
	h.coord.params["camp"] = &execstate.CampaignParams{MaxRetries: 1, CampaignType: "key_check"}
	h.activate("camp", "card1", 0)
	if n := len(h.packets()); n != 0 {
		t.Fatalf("%d SMS without new keys", n)
	}
	h.expect("pending", "no new keys to check")
	h.resend()
	if n := len(h.packets()); n != 1 {
		t.Fatalf("%d SMS", n)
	}
	h.timeoutNow() // no answer with the current keys either
	h.expect("failed", "needs attention")
	if fmt.Sprint(rot.log) != "[needs attention]" {
		t.Fatalf("recorded %v", rot.log)
	}
}

// Without a key rotator (not wired) a key rotation fails its cards.
func TestKeyRotationNeedsRotator(t *testing.T) {
	h := newHarness(t, 1, "camp")
	h.coord.params["camp"] = &execstate.CampaignParams{MaxRetries: 1, CampaignType: "key_rotation", ToKVN: 4}
	h.activate("camp", "card1", 0)
	if n := len(h.packets()); n != 0 {
		t.Fatalf("%d SMS", n)
	}
	h.expect("failed", "key rotation is not enabled")
}
