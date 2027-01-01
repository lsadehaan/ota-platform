package executor

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap/zaptest"

	"ota-platform/internal/db"
	"ota-platform/internal/execstate"
	"ota-platform/internal/keystore"
	"ota-platform/internal/pipeline"
)

// ---- fakes ----

type fakeCoord struct {
	mu      sync.Mutex
	status  map[string]string
	states  map[string]*execstate.CardState // stands for cache + card_execution_states
	cmds    map[string][]execstate.CampaignCommandCache
	params  map[string]*execstate.CampaignParams
	profile db.Profile
}

func (f *fakeCoord) GetCampaignStatus(_ context.Context, id string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status[id], nil
}
func (f *fakeCoord) SetCardState(_ context.Context, campaignID, cardID string, st *execstate.CardState) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := *st
	f.states[campaignID+"/"+cardID] = &c
	return nil
}
func (f *fakeCoord) GetCardState(_ context.Context, campaignID, cardID string) (*execstate.CardState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if st, ok := f.states[campaignID+"/"+cardID]; ok {
		c := *st
		return &c, nil
	}
	return &execstate.CardState{CampaignID: campaignID, CurrentStep: 1, Status: "pending"}, nil
}
func (f *fakeCoord) EvictCardState(string, string) {} // the "database" keeps it
func (f *fakeCoord) GetCachedProfile(_ context.Context, _ string, out interface{}) error {
	b, _ := json.Marshal(f.profile)
	return json.Unmarshal(b, out)
}
func (f *fakeCoord) CacheProfile(context.Context, string, interface{}) error { return nil }
func (f *fakeCoord) GetCachedCampaignParams(_ context.Context, id string) (*execstate.CampaignParams, error) {
	return f.params[id], nil
}
func (f *fakeCoord) CacheCampaignParams(context.Context, string, *execstate.CampaignParams) error {
	return nil
}
func (f *fakeCoord) GetCampaignCommands(_ context.Context, id string) ([]execstate.CampaignCommandCache, error) {
	return f.cmds[id], nil
}
func (f *fakeCoord) CacheCampaignCommands(context.Context, string, []execstate.CampaignCommandCache) error {
	return nil
}

type fakeLeases struct {
	mu     sync.Mutex
	holder map[string]string // card -> campaign
	order  []string          // campaign start order
	coord  *fakeCoord
	stored map[string][]pipeline.CardEvent // what an earlier engine left
}

func (l *fakeLeases) Acquire(_ context.Context, card, campaign string) (bool, string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if h, ok := l.holder[card]; ok && h != campaign {
		return false, h, nil
	}
	l.holder[card] = campaign
	return true, campaign, nil
}
func (l *fakeLeases) Release(_ context.Context, card, campaign string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.holder[card] == campaign {
		delete(l.holder, card)
	}
	return nil
}
func (l *fakeLeases) NextQueued(ctx context.Context, card string) (*QueuedCard, error) {
	for _, c := range l.order {
		st, _ := l.coord.GetCardState(ctx, c, card)
		if st != nil && st.Status == "queued" {
			return &QueuedCard{CampaignID: c, CardID: card, Step: st.CurrentStep, RetryCount: st.RetryCount}, nil
		}
	}
	return nil, nil
}
func (l *fakeLeases) TakeStored(card string) []pipeline.CardEvent {
	l.mu.Lock()
	defer l.mu.Unlock()
	evs := l.stored[card]
	delete(l.stored, card)
	return evs
}
func (l *fakeLeases) KeepStored(evs []pipeline.CardEvent) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.stored[evs[0].CardID] = evs
}
func (l *fakeLeases) CardsWithStored() []string { return nil }

func (l *fakeLeases) Enter(string) (func(), bool) { return func() {}, true }

func (l *fakeLeases) ReadyQueued(context.Context) ([]QueuedCard, error) { return nil, nil }
func (l *fakeLeases) Overdue(context.Context, time.Duration) ([]OverdueCard, error) {
	return nil, nil
}

type fakeKeys struct{}

func (fakeKeys) GetKeys(_ context.Context, cardID string) (*keystore.CardKeyMaterial, error) {
	// Placeholder test keys (not any real card's).
	k, _ := hex.DecodeString("000102030405060708090a0b0c0d0e0f")
	return &keystore.CardKeyMaterial{Keysets: map[byte]*keystore.SCP80Keyset{1: {KIc: k, KID: k}, 3: {KIc: k, KID: k}}, KVN: 3, ProfileID: "p1", MSISDN: "msisdn-" + cardID}, nil
}

type captured struct {
	mu     sync.Mutex
	msgs   []interface{}
	due    []time.Time             // Push: when each queued event is due
	stored []pipeline.MessageEvent // PublishDurable: the events committed
}

func (c *captured) Publish(_ context.Context, m interface{}) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.msgs = append(c.msgs, m)
	return nil
}
func (c *captured) Close() error { return nil }

// PublishDurable records the action as committed; Publish only queues it.
func (c *captured) PublishDurable(_ context.Context, a pipeline.MessageEvent) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.msgs = append(c.msgs, a)
	c.stored = append(c.stored, a)
	return nil
}

// storedPoR reports whether an update with the MT's PoR is committed.
func (c *captured) storedPoR(mt string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, a := range c.stored {
		if a.Event == pipeline.EventAnswer && a.MessageID == mt && a.PoR != nil {
			return true
		}
	}
	return false
}

// Push records a queued event (the engine's event queue).
func (c *captured) Push(ev pipeline.CardEvent, at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.msgs = append(c.msgs, ev)
	c.due = append(c.due, at)
}

func (c *captured) dueTimes() []time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	d := c.due
	c.due = nil
	return d
}
func (c *captured) take() []interface{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	m := c.msgs
	c.msgs, c.due = nil, nil
	return m
}

type stateLog struct {
	mu      sync.Mutex
	rows    []pipeline.CardStateChange
	onWrite func(pipeline.CardStateChange) // called for each change, if set
}

func (s *stateLog) WriteCardState(_ context.Context, ev pipeline.CardStateChange) error {
	if s.onWrite != nil {
		s.onWrite(ev)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows = append(s.rows, ev)
	return nil
}

func (s *stateLog) WriteCardStateDurable(ctx context.Context, ev pipeline.CardStateChange) error {
	return s.WriteCardState(ctx, ev)
}

type fakeCounters struct {
	mu sync.Mutex
	n  map[string]int64
}

func (c *fakeCounters) IncrCounter(_ context.Context, card, app string) (int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n[card+app]++
	return c.n[card+app], nil
}
func (c *fakeCounters) EvictCard(string) {}

// ---- harness ----

type harness struct {
	t       *testing.T
	w       *CardWorker
	coord   *fakeCoord
	leases  *fakeLeases
	sms     *captured
	logs    *captured
	events  *captured
	states  *stateLog
	timeout time.Duration
}

var tar = []byte{0xb0, 0x00, 0x12}

func newHarness(t *testing.T, maxAttempts int, campaigns ...string) *harness {
	coord := &fakeCoord{
		status:  map[string]string{},
		states:  map[string]*execstate.CardState{},
		cmds:    map[string][]execstate.CampaignCommandCache{},
		params:  map[string]*execstate.CampaignParams{},
		profile: db.Profile{Name: "lab", PID: 0x7f, DCS: 0xf6, BufferSize: 140, MaxConcatSMS: 1},
	}
	script, _ := hex.DecodeString("00a4000c026f7b00b000000c")
	for _, c := range campaigns {
		coord.status[c] = "running"
		coord.params[c] = &execstate.CampaignParams{MaxRetries: maxAttempts}
		coord.cmds[c] = []execstate.CampaignCommandCache{{
			Sequence: 1, ApplicationID: "app", Script: script, ExpectResponse: true, TAR: tar,
			KIcAlgo: "AES", KIcMode: "AES_CBC", KIdAlgo: "AES", KIdMode: "AES_CMAC",
			CertMode: "CC", Ciphered: true, CounterMode: "COUNTER_MUST_BE_HIGHER",
			PORMode: "REPLY_ALWAYS", PORProtocol: "SMS_DELIVER_REPORT", PORCertMode: "NO_SECURITY",
		}}
	}
	h := &harness{t: t, coord: coord, sms: &captured{}, logs: &captured{}, events: &captured{}, states: &stateLog{}, timeout: 90 * time.Second}
	h.leases = &fakeLeases{holder: map[string]string{}, order: campaigns, coord: coord}
	h.w = NewCardWorker(nil, coord, h.leases, h.timeout, fakeKeys{}, nil, h.sms, h.logs, h.events, pipeline.NewThrottle(), h.states,
		&fakeCounters{n: map[string]int64{}}, nil, zaptest.NewLogger(t))
	return h
}

func (h *harness) handle(ev pipeline.CardEvent) {
	h.t.Helper()
	if ev.EventID == "" {
		ev.EventID = fmt.Sprint(time.Now().UnixNano())
	}
	if err := h.w.HandleCardEvent(context.Background(), &ev); err != nil {
		h.t.Fatalf("%s: %v", ev.Type, err)
	}
}

func (h *harness) activate(campaign, card string, retry int) {
	h.handle(pipeline.CardEvent{Type: "card.activate", CampaignID: campaign, CardID: card, Step: 1, RetryCount: retry})
}

func (h *harness) state(campaign, card string) *execstate.CardState {
	st, _ := h.coord.GetCardState(context.Background(), campaign, card)
	if st == nil {
		h.t.Fatalf("no state for %s/%s", campaign, card)
	}
	return st
}

// porUD is an unsecured PoR in the SMS-DELIVER-REPORT user data:
// UDH 027100, RPL, RHL 0a, TAR, CNTR, PCNTR 00, status, data.
func porUD(status byte, data string) string { return porUDFor(1, status, data) }

// porUDFor is porUD for the command with this counter.
func porUDFor(counter int64, status byte, data string) string {
	d, _ := hex.DecodeString(data)
	rpl := 1 + 10 + len(d)
	return fmt.Sprintf("027100%04x0a%x%010x00%02x%s", rpl, tar, counter, status, data)
}

// packets returns the SMS sent since the last call.
func (h *harness) packets() []string {
	var out []string
	for _, m := range h.sms.take() {
		sms := m.(pipeline.SendSMSMessage)
		out = append(out, hex.EncodeToString(sms.Parts[0].Payload))
	}
	return out
}

func (h *harness) receipt(status string) {
	h.handle(pipeline.CardEvent{Type: "card.dlr_received", CampaignID: "camp", CardID: "card1",
		MsgID: h.state("camp", "card1").LastMsgID, DLRStatus: status})
}

func (h *harness) timeoutNow() {
	h.handle(pipeline.CardEvent{Type: "card.response_timeout", CampaignID: "camp", CardID: "card1",
		MsgID: h.state("camp", "card1").LastMsgID, Awaiting: h.state("camp", "card1").Status})
}

// mo is a PoR that the card sends as an SMS-SUBMIT: no MT id comes with it.
func (h *harness) mo(ud string) {
	h.handle(pipeline.CardEvent{Type: "card.mo_received", CampaignID: "camp", CardID: "card1", PayloadHex: ud, Transport: "mo_sms"})
}

// resend runs the one activation that is due.
func (h *harness) resend() {
	h.t.Helper()
	acts := h.activations()
	if len(acts) != 1 {
		h.t.Fatalf("%d activations, want 1", len(acts))
	}
	h.handle(acts[0])
}

func (h *harness) expect(status, errText string) {
	h.t.Helper()
	if st := h.state("camp", "card1"); st.Status != status {
		h.t.Fatalf("status %s, want %s", st.Status, status)
	}
	if last := h.states.rows[len(h.states.rows)-1]; !strings.Contains(last.LastError, errText) {
		h.t.Fatalf("error text %q, want %q", last.LastError, errText)
	}
}

// command changes the campaign's commands.
func (h *harness) command(change func(*execstate.CampaignCommandCache)) {
	for i := range h.coord.cmds["camp"] {
		change(&h.coord.cmds["camp"][i])
	}
}

func noResponse(c *execstate.CampaignCommandCache) { c.ExpectResponse = false }

// noCheck: the card takes any counter (AES cannot be used that way).
func noCheck(c *execstate.CampaignCommandCache) {
	c.CounterMode = "COUNTER_NO_REPLAY"
	c.KIcAlgo, c.KIcMode, c.KIdAlgo, c.KIdMode = "DES", "TRIPLE_DES_CBC_2_KEYS", "DES", "TRIPLE_DES_CBC_2_KEYS"
}

func (h *harness) activations() []pipeline.CardEvent {
	var out []pipeline.CardEvent
	for _, m := range h.events.take() {
		if ev, ok := m.(pipeline.CardEvent); ok && ev.Type == "card.activate" {
			out = append(out, ev)
		}
	}
	return out
}

// ---- tests ----

// A card runs one campaign at a time: the second campaign queues and starts
// when the first one is done with the card.
func TestCardQueuesBehindRunningCampaign(t *testing.T) {
	h := newHarness(t, 1, "campA", "campB")
	h.activate("campA", "card1", 0)
	if st := h.state("campA", "card1"); st.Status != "awaiting_dlr" {
		t.Fatalf("A: %s", st.Status)
	}
	h.activate("campB", "card1", 0)
	if st := h.state("campB", "card1"); st.Status != "queued" {
		t.Fatalf("B: %s, want queued", st.Status)
	}
	if n := len(h.sms.take()); n != 1 {
		t.Fatalf("%d SMS sent, want 1 (B must wait)", n)
	}

	msgA := h.state("campA", "card1").LastMsgID
	h.handle(pipeline.CardEvent{Type: "card.dlr_received", CampaignID: "campA", CardID: "card1", MsgID: msgA, DLRStatus: "DELIVRD", HasPoR: true})
	if st := h.state("campA", "card1"); st.Status != "awaiting_por" {
		t.Fatalf("A after DLR: %s", st.Status)
	}
	h.handle(pipeline.CardEvent{Type: "card.mo_received", CampaignID: "campA", CardID: "card1", MsgID: msgA,
		PayloadHex: porUD(0x00, "019000"), Transport: "deliver_report"})
	if st := h.state("campA", "card1"); st.Status != "completed" {
		t.Fatalf("A after PoR: %s", st.Status)
	}
	if _, held := h.leases.holder["card1"]; held {
		t.Fatal("A kept the card")
	}
	acts := h.activations()
	if len(acts) != 1 || acts[0].CampaignID != "campB" {
		t.Fatalf("wake-up: %+v", acts)
	}
	h.handle(acts[0])
	if st := h.state("campB", "card1"); st.Status != "awaiting_dlr" {
		t.Fatalf("B after wake-up: %s", st.Status)
	}
	if n := len(h.sms.take()); n != 1 {
		t.Fatalf("B sent %d SMS", n)
	}
}

// The PoR in the delivery report is decoded and stored on the MT; the MO row
// links to the MT.
func TestPoRDecodedAndLinked(t *testing.T) {
	h := newHarness(t, 1, "camp")
	h.activate("camp", "card1", 0)
	mt := h.state("camp", "card1").LastMsgID
	h.logs.take()
	h.handle(pipeline.CardEvent{Type: "card.mo_received", CampaignID: "camp", CardID: "card1", MsgID: mt,
		PayloadHex: porUD(0x00, "019000ffffffffffffffffffffffff"), Transport: "deliver_report"})
	var mo, answer pipeline.MessageEvent
	for _, m := range h.logs.take() {
		ev := m.(pipeline.MessageEvent)
		if ev.Event == pipeline.EventMade && ev.Direction == "MO" {
			mo = ev
		}
		if ev.Event == pipeline.EventAnswer && ev.MessageID == mt {
			answer = ev
		}
	}
	if mo.MessageID == "" || mo.MTID != mt || mo.Transport != "deliver_report" || mo.PoR == nil {
		t.Fatalf("MO row: %+v", mo)
	}
	por := answer.PoR
	if por == nil || !por.OK || por.TAR != "b00012" || por.LastSW != "9000" ||
		por.ResponseDataHex != "ffffffffffffffffffffffff" || por.CommandsExecuted == nil || *por.CommandsExecuted != 1 {
		t.Fatalf("MT PoR: %+v", por)
	}
	if answer.MOID != mo.MessageID {
		t.Fatal("MT not linked to MO")
	}
	if st := h.state("camp", "card1"); st.Status != "completed" {
		t.Fatalf("state %s", st.Status)
	}
	// The final state row carries the PoR, so a finished card always has it.
	last := h.states.rows[len(h.states.rows)-1]
	if last.Status != "completed" || last.PoR == nil || last.PoR.LastSW != "9000" {
		t.Fatalf("final state row: %+v", last)
	}
}

// The MT's PoR is committed before the card's final state is written: the
// campaign completes from the card states, and a client that reads the
// messages once it shows completed must find the PoR. Before, the PoR went to
// the batched message writer and the final state to the card state writer,
// and the PoR could land seconds after the campaign showed completed.
func TestPoRStoredBeforeFinalState(t *testing.T) {
	for _, tc := range []struct {
		name, ud, final string
	}{
		{"ok", porUD(0x00, "019000"), "completed"},
		{"refused", porUD(0x06, ""), "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, 1, "camp")
			h.activate("camp", "card1", 0)
			mt := h.state("camp", "card1").LastMsgID
			finals := 0
			h.states.onWrite = func(ev pipeline.CardStateChange) {
				if ev.Status != tc.final {
					return
				}
				finals++
				if !h.logs.storedPoR(mt) {
					t.Errorf("card %s before the MT's PoR was stored", ev.Status)
				}
			}
			h.handle(pipeline.CardEvent{Type: "card.mo_received", CampaignID: "camp", CardID: "card1", MsgID: mt,
				PayloadHex: tc.ud, Transport: "deliver_report"})
			if finals != 1 {
				t.Fatalf("%d %s state writes, want 1 (state %s)", finals, tc.final, h.state("camp", "card1").Status)
			}
		})
	}
}

// A report with no user data (PoR by SMS-SUBMIT, or none) is not a
// response packet: the card keeps waiting and completes on the real PoR.
func TestEmptyReportPayloadIgnored(t *testing.T) {
	h := newHarness(t, 1, "camp")
	h.activate("camp", "card1", 0)
	mt := h.state("camp", "card1").LastMsgID
	h.handle(pipeline.CardEvent{Type: "card.mo_received", CampaignID: "camp", CardID: "card1", MsgID: mt,
		PayloadHex: "", Transport: "deliver_report"})
	if st := h.state("camp", "card1"); st.Status == "failed" || st.Status == "completed" {
		t.Fatalf("state after an empty report: %s", st.Status)
	}
	h.handle(pipeline.CardEvent{Type: "card.mo_received", CampaignID: "camp", CardID: "card1", MsgID: mt,
		PayloadHex: porUD(0x00, "019000"), Transport: "mo_sms"})
	if st := h.state("camp", "card1"); st.Status != "completed" {
		t.Fatalf("state %s", st.Status)
	}
}

// A receipt that carries the PoR (network path) completes the card in one
// event: report first, then the PoR.
func TestReceiptWithPoR(t *testing.T) {
	h := newHarness(t, 1, "camp")
	h.activate("camp", "card1", 0)
	mt := h.state("camp", "card1").LastMsgID
	h.handle(pipeline.CardEvent{Type: "card.dlr_received", CampaignID: "camp", CardID: "card1", MsgID: mt,
		DLRStatus: "DELIVRD", HasPoR: true, PayloadHex: porUD(0x00, "019000")})
	if st := h.state("camp", "card1"); st.Status != "completed" {
		t.Fatalf("state %s", st.Status)
	}
	var seq []string
	for _, r := range h.states.rows {
		seq = append(seq, fmt.Sprintf("%d:%s", r.TransitionSeq, r.Status))
	}
	if fmt.Sprint(seq) != "[1:awaiting_dlr 2:awaiting_por 3:completed]" {
		t.Fatalf("transitions %v", seq)
	}
	if por := h.states.rows[2].PoR; por == nil || por.Transport != "deliver_report" {
		t.Fatalf("PoR %+v", por)
	}
}

// A failed delivery whose report carries the card's PoR is decided by the
// PoR: no resend (a resent packet would be rejected the same way).
func TestFailedReportWithPoRDoesNotResend(t *testing.T) {
	h := newHarness(t, 3, "camp")
	h.activate("camp", "card1", 0)
	mt := h.state("camp", "card1").LastMsgID
	h.handle(pipeline.CardEvent{Type: "card.dlr_received", CampaignID: "camp", CardID: "card1", MsgID: mt,
		DLRStatus: "UNDELIV", ErrorCode: "032", HasPoR: true, DeliverReportHex: "40d4077ff60e" + porUD(0x02, "")})
	if st := h.state("camp", "card1"); st.Status != "awaiting_dlr" {
		t.Fatalf("after report: %s", st.Status)
	}
	h.handle(pipeline.CardEvent{Type: "card.mo_received", CampaignID: "camp", CardID: "card1", MsgID: mt,
		PayloadHex: porUD(0x02, ""), Transport: "deliver_report"})
	st := h.state("camp", "card1")
	if st.Status != "failed" {
		t.Fatalf("after PoR: %s", st.Status)
	}
	last := h.states.rows[len(h.states.rows)-1]
	if !strings.Contains(last.LastError, "status 02") {
		t.Fatalf("error text: %q", last.LastError)
	}
	if acts := h.activations(); len(acts) != 0 {
		t.Fatalf("resent: %+v", acts)
	}
}

// A failed delivery without a PoR is resent while attempts are left.
func TestFailedReportResendsThenFails(t *testing.T) {
	h := newHarness(t, 2, "camp")
	h.activate("camp", "card1", 0)
	mt1 := h.state("camp", "card1").LastMsgID
	h.handle(pipeline.CardEvent{Type: "card.dlr_received", CampaignID: "camp", CardID: "card1", MsgID: mt1,
		DLRStatus: "UNDELIV", DeliverReportHex: "00d500"})
	acts := h.activations()
	if len(acts) != 1 || acts[0].RetryCount != 1 {
		t.Fatalf("resend: %+v", acts)
	}
	if st := h.state("camp", "card1"); st.Status != "pending" || st.RetryCount != 1 {
		t.Fatalf("before resend: %+v", st)
	}
	h.handle(acts[0])
	mt2 := h.state("camp", "card1").LastMsgID
	if mt2 == mt1 {
		t.Fatal("same MT id on resend")
	}
	// A late report for the first attempt changes nothing.
	h.handle(pipeline.CardEvent{Type: "card.dlr_received", CampaignID: "camp", CardID: "card1", MsgID: mt1, DLRStatus: "UNDELIV"})
	if st := h.state("camp", "card1"); st.Status != "awaiting_dlr" || st.LastMsgID != mt2 {
		t.Fatalf("stale report applied: %+v", st)
	}
	h.handle(pipeline.CardEvent{Type: "card.dlr_received", CampaignID: "camp", CardID: "card1", MsgID: mt2,
		DLRStatus: "UNDELIV", DeliverReportHex: "00d500"})
	if st := h.state("camp", "card1"); st.Status != "failed" {
		t.Fatalf("after 2 attempts: %s", st.Status)
	}
	last := h.states.rows[len(h.states.rows)-1]
	if !strings.Contains(last.LastError, "TP-FCS D5 (SIM data download error)") {
		t.Fatalf("error text: %q", last.LastError)
	}
}

// No answer in time: resend, then fail; a timeout for an older MT is ignored.
func TestResponseTimeout(t *testing.T) {
	h := newHarness(t, 2, "camp")
	h.activate("camp", "card1", 0)
	mt1 := h.state("camp", "card1").LastMsgID
	h.handle(pipeline.CardEvent{Type: "card.response_timeout", CampaignID: "camp", CardID: "card1", MsgID: mt1, Awaiting: "awaiting_dlr"})
	acts := h.activations()
	if len(acts) != 1 {
		t.Fatalf("no resend after timeout")
	}
	h.handle(acts[0])
	h.handle(pipeline.CardEvent{Type: "card.response_timeout", CampaignID: "camp", CardID: "card1", MsgID: mt1, Awaiting: "awaiting_dlr"})
	if st := h.state("camp", "card1"); st.Status != "awaiting_dlr" {
		t.Fatalf("old timeout applied: %s", st.Status)
	}
	mt2 := h.state("camp", "card1").LastMsgID
	h.handle(pipeline.CardEvent{Type: "card.dlr_received", CampaignID: "camp", CardID: "card1", MsgID: mt2, DLRStatus: "DELIVRD"})
	h.handle(pipeline.CardEvent{Type: "card.response_timeout", CampaignID: "camp", CardID: "card1", MsgID: mt2, Awaiting: "awaiting_por"})
	if st := h.state("camp", "card1"); st.Status != "unknown" {
		t.Fatalf("after timeout: %s", st.Status)
	}
	last := h.states.rows[len(h.states.rows)-1]
	if !strings.Contains(last.LastError, "no proof of receipt") {
		t.Fatalf("error text: %q", last.LastError)
	}
}

// Transition numbers continue from the persisted state (e.g. the pending
// row the campaign start wrote), so every change is a new row.
func TestTransitionSeqContinues(t *testing.T) {
	h := newHarness(t, 1, "camp")
	h.coord.states["camp/card1"] = &execstate.CardState{CampaignID: "camp", CurrentStep: 1, Status: "pending", TransitionSeq: 4}
	h.activate("camp", "card1", 0)
	mt := h.state("camp", "card1").LastMsgID
	h.handle(pipeline.CardEvent{Type: "card.dlr_received", CampaignID: "camp", CardID: "card1", MsgID: mt, DLRStatus: "DELIVRD"})
	var seqs []int64
	for _, r := range h.states.rows {
		seqs = append(seqs, r.TransitionSeq)
	}
	if fmt.Sprint(seqs) != "[5 6]" {
		t.Fatalf("seqs %v", seqs)
	}
}

// A repeated activation (e.g. after a restart) does not send twice.
func TestRepeatedActivationIgnored(t *testing.T) {
	h := newHarness(t, 1, "camp")
	h.activate("camp", "card1", 0)
	h.activate("camp", "card1", 0)
	if n := len(h.sms.take()); n != 1 {
		t.Fatalf("%d SMS", n)
	}
}

// Paused campaigns do not send; aborted ones ignore late answers.
func TestPausedAndAborted(t *testing.T) {
	h := newHarness(t, 1, "camp")
	h.coord.status["camp"] = "paused"
	h.activate("camp", "card1", 0)
	if n := len(h.sms.take()); n != 0 {
		t.Fatalf("paused campaign sent %d", n)
	}
	h.coord.status["camp"] = "running"
	h.w.InvalidateCampaignCache("camp")
	h.activate("camp", "card1", 0)
	mt := h.state("camp", "card1").LastMsgID
	h.coord.status["camp"] = "aborted"
	h.w.InvalidateCampaignCache("camp")
	h.handle(pipeline.CardEvent{Type: "card.dlr_received", CampaignID: "camp", CardID: "card1", MsgID: mt, DLRStatus: "UNDELIV"})
	if st := h.state("camp", "card1"); st.Status != "awaiting_dlr" {
		t.Fatalf("aborted campaign changed: %s", st.Status)
	}
}
