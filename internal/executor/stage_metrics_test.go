package executor

import (
	"testing"

	"ota-platform/internal/pipeline"
	"ota-platform/internal/stagemetrics"
	"ota-platform/internal/stagemetrics/stagemetricstest"
)

// Each SMS the card worker hears about gets one outcome: from its receipt, the
// card's answer or the response timeout.
func TestStageOutcomes(t *testing.T) {
	porOK := porUD(0x00, "019000")
	for _, c := range []struct {
		name  string
		setup func(*harness)
		run   func(*harness)
		want  map[stagemetrics.Outcome]int64
	}{
		{"delivered without an answer expected", func(h *harness) { h.command(noResponse) },
			func(h *harness) { h.receipt("DELIVRD") }, map[stagemetrics.Outcome]int64{stagemetrics.Delivered: 1}},
		{"answer by SMS after the receipt", nil,
			func(h *harness) { h.receipt("DELIVRD"); h.mo(porOK) }, map[stagemetrics.Outcome]int64{stagemetrics.Delivered: 1}},
		{"answer in the receipt", nil, func(h *harness) {
			h.handle(pipeline.CardEvent{Type: "card.dlr_received", CampaignID: "camp", CardID: "card1",
				MsgID: h.state("camp", "card1").LastMsgID, DLRStatus: "DELIVRD", HasPoR: true, PayloadHex: porOK})
		}, map[stagemetrics.Outcome]int64{stagemetrics.Delivered: 1}},
		{"no answer", nil,
			func(h *harness) { h.receipt("DELIVRD"); h.timeoutNow() }, map[stagemetrics.Outcome]int64{stagemetrics.NoPoR: 1}},
		{"no receipt", nil,
			func(h *harness) { h.timeoutNow() }, map[stagemetrics.Outcome]int64{stagemetrics.Failed: 1}},
		{"unknown subscriber", nil, func(h *harness) { h.failureReceipt(1) },
			map[stagemetrics.Outcome]int64{stagemetrics.UnknownSubscriber: 1}},
		{"absent subscriber", nil, func(h *harness) { h.failureReceipt(27) },
			map[stagemetrics.Outcome]int64{stagemetrics.AbsentSubscriber: 1}},
		{"other failure", nil, func(h *harness) { h.failureReceipt(34) },
			map[stagemetrics.Outcome]int64{stagemetrics.Failed: 1}},
		{"unknown outcome", func(h *harness) { h.command(noResponse) },
			func(h *harness) { h.receipt("UNKNOWN") }, map[stagemetrics.Outcome]int64{stagemetrics.Failed: 1}},
		// the transport counted the failed submit
		{"failed submit", nil, func(h *harness) { h.receipt(pipeline.DLRFailedSubmit) }, nil},
		// back-pressure has no outcome until the card is not sent again
		{"back-pressure for too long and no attempts left", func(h *harness) { h.w.refusedFor = 0 }, func(h *harness) {
			h.handle(pipeline.CardEvent{Type: "card.dlr_received", CampaignID: "camp", CardID: "card1",
				MsgID: h.state("camp", "card1").LastMsgID, DLRStatus: pipeline.DLRFailedSubmit, Backpressure: true})
		}, map[stagemetrics.Outcome]int64{stagemetrics.Failed: 1}},
		{"undecodable answer", nil, func(h *harness) { h.mo("0271000005") },
			map[stagemetrics.Outcome]int64{stagemetrics.Delivered: 1}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, 1, "camp")
			rec, read := stagemetricstest.New(t)
			h.w.SetStageMetrics(rec)
			if c.setup != nil {
				c.setup(h)
			}
			h.activate("camp", "card1", 0)
			c.run(h)
			got := read().Messages
			for _, o := range stagemetrics.Outcomes {
				if got[o] != c.want[o] {
					t.Errorf("%s = %d, want %d", o, got[o], c.want[o])
				}
			}
		})
	}
}

// failureReceipt is an UNDELIV receipt with this MAP error.
func (h *harness) failureReceipt(mapError int) {
	h.handle(pipeline.CardEvent{Type: "card.dlr_received", CampaignID: "camp", CardID: "card1",
		MsgID: h.state("camp", "card1").LastMsgID, DLRStatus: "UNDELIV", MAPError: mapError})
}
