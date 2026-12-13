package executor

import (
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
}

func (f *fakeRotator) PutKey(_ context.Context, cardID string, fromKVN, toKVN, secureKVN byte) ([]byte, error) {
	f.putKey = append(f.putKey, fmt.Sprintf("%s %02x→%02x under %02x", cardID, fromKVN, toKVN, secureKVN))
	return hex.DecodeString("80d8038100")
}

func (f *fakeRotator) Confirm(_ context.Context, _ string, _, _ byte, data []byte) (string, error) {
	f.confirm = append(f.confirm, data)
	return f.problem, nil
}

// A key rotation sends the card's own PUT KEY and completes only when the
// card's answer confirms the new keys.
func TestKeyRotationCampaign(t *testing.T) {
	for _, c := range []struct {
		problem, status string
	}{{"", "completed"}, {"wrong check values", "failed"}} {
		h := newHarness(t, 1, "camp")
		rot := &fakeRotator{problem: c.problem}
		h.w.SetKeyRotator(rot)
		h.coord.params["camp"] = &execstate.CampaignParams{MaxRetries: 1, CampaignType: "key_rotation", FromKVN: 3, ToKVN: 4}

		h.activate("camp", "card1", 0)
		if len(h.packets()) != 1 || fmt.Sprint(rot.putKey) != "[card1 03→04 under 03]" {
			t.Fatalf("PUT KEY built %v", rot.putKey)
		}
		mt := h.state("camp", "card1").LastMsgID
		h.handle(pipeline.CardEvent{Type: "card.dlr_received", CampaignID: "camp", CardID: "card1", MsgID: mt,
			DLRStatus: "DELIVRD", HasPoR: true, PayloadHex: porUD(0x00, "019000"+"04112233445566778899")})
		if len(rot.confirm) != 1 || hex.EncodeToString(rot.confirm[0]) != "04112233445566778899" {
			t.Fatalf("confirmed with %x", rot.confirm)
		}
		h.expect(c.status, c.problem)
	}
}

// Without a key rotator (not wired) a key rotation fails its cards.
func TestKeyRotationNeedsRotator(t *testing.T) {
	h := newHarness(t, 1, "camp")
	h.coord.params["camp"] = &execstate.CampaignParams{MaxRetries: 1, CampaignType: "key_rotation", FromKVN: 3, ToKVN: 4}
	h.activate("camp", "card1", 0)
	if n := len(h.packets()); n != 0 {
		t.Fatalf("%d SMS", n)
	}
	h.expect("failed", "key rotation is not enabled")
}
