package transport

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap/zaptest"

	"github.com/idnteq/go-smsc/smpp"
	"ota-platform/internal/execstate"
	"ota-platform/internal/pipeline"
	"ota-platform/internal/stagemetrics"
	"ota-platform/internal/stagemetrics/stagemetricstest"
)

// fakeCoordination finds the message for any part, as after its first receipt.
type fakeCoordination struct{ parts int }

func (f fakeCoordination) FindMT(_ context.Context, id string) (*execstate.SMPPMapping, error) {
	return &execstate.SMPPMapping{MsgID: "mt", CardID: "card", CampaignID: "camp", Part: int(id[2] - '0'), Parts: f.parts}, nil
}
func (fakeCoordination) PartReceipts(context.Context, string) ([]execstate.PartReceipt, error) {
	return nil, nil
}
func (fakeCoordination) ActiveCampaign(context.Context, string) (string, error) { return "", nil }
func (fakeCoordination) Outstanding(context.Context, string) ([]string, error) {
	return nil, nil
}
func (fakeCoordination) GetCampaignStatus(context.Context, string) (string, error) {
	return "running", nil
}

// fakeSMSC answers submits in order: nil accepts, an error refuses.
type fakeSMSC struct {
	SMPPClient
	answers []error
	n       int
	down    bool
}

func (f *fakeSMSC) ActiveConnections() int {
	if f.down {
		return 0
	}
	return 1
}

func (f *fakeSMSC) Submit(*smpp.SubmitRequest) (*smpp.SubmitResponse, error) {
	f.n++
	if f.n <= len(f.answers) && f.answers[f.n-1] != nil {
		var se *smpp.StatusError
		if errors.As(f.answers[f.n-1], &se) {
			return &smpp.SubmitResponse{Error: se}, nil
		}
		return nil, f.answers[f.n-1]
	}
	return &smpp.SubmitResponse{MessageID: fmt.Sprint("id", f.n)}, nil
}

type receipt struct {
	part   int
	status string
	por    bool
}

// send submits a message of n parts and returns the events of the receipts.
func send(t *testing.T, n int, smsc *fakeSMSC, receipts ...receipt) []pipeline.CardEvent {
	t.Helper()
	return sendWith(t, nil, n, smsc, receipts...)
}

// sendWith is send with the stage outcomes counted by rec (nil: not counted).
func sendWith(t *testing.T, rec *stagemetrics.Recorder, n int, smsc *fakeSMSC, receipts ...receipt) []pipeline.CardEvent {
	t.Helper()
	g := NewInProcessGateway(smpp.Config{}, smpp.PoolConfig{}, pipeline.NewBus(testBus), fakeCoordination{n}, &engines{}, nil, zaptest.NewLogger(t))
	g.SetStageMetrics(rec)
	g.smppPool = smsc
	got := workers(g)
	msg := pipeline.SendSMSMessage{MsgID: "mt", CardID: "card", CampaignID: "camp"}
	for i := range n {
		msg.Parts = append(msg.Parts, pipeline.SMSPart{Sequence: i + 1, Total: n})
	}
	if err := g.HandleSendSMS(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	for _, r := range receipts {
		d := &smpp.Deliver{ESMClass: 0x04, TLVs: smpp.TLVSet{},
			Payload: []byte(fmt.Sprintf("id:id%d sub:001 dlvrd:000 submit date:2612101200 done date:2612101200 stat:%s err:0%02d text:", r.part, r.status, r.part))}
		if r.por {
			// SMS-DELIVER-REPORT for RP-ACK: PID, DCS and a response packet.
			d.TLVs[TagDeliverReport], _ = hex.DecodeString("40077ff6" + "13" + "027100000e0ab0001200000000010000019000")
		}
		if err := g.deliverHandler(d); err != nil {
			t.Fatal(err)
		}
	}
	return got()
}

// engines is a number of engines of which this one owns the cards in mine (nil:
// all).
type engines struct {
	mine    map[string]bool
	mu      sync.Mutex
	passed  []string // cards whose messages were passed on
	refuses int      // so many times the other engine does not take them
	sent    string   // the message that the other engine remembers
	holds   string   // the message that it did not send yet
	silent  bool     // it does not answer
	gaveUp  bool     // it does not wait for the message any more
}

func (e *engines) Offer(_ context.Context, d *smpp.Deliver) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if receiptID(d) != e.sent {
		return false
	}
	e.passed = append(e.passed, "offered")
	return true
}

func (e *engines) Wanted(context.Context, MessageRef) bool { return !e.gaveUp }
func (e *engines) Holds(_ context.Context, msgID string) (bool, error) {
	if e.silent {
		return false, errors.New("no answer")
	}
	return e.holds != "" && e.holds == msgID, nil
}
func (e *engines) Alone() bool                      { return e.mine == nil }
func (e *engines) Mine(card string) bool            { return e.mine == nil || e.mine[card] }
func (e *engines) Enter(card string) (func(), bool) { return func() {}, e.Mine(card) }
func (e *engines) PassOn(_ context.Context, card string, _ *smpp.Deliver) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.refuses > 0 {
		e.refuses--
		return errors.New("not mine either")
	}
	e.passed = append(e.passed, card)
	return nil
}

// workers takes the gateway's events as the executor does; the function returns
// those taken so far.
func workers(g *InProcessGateway) func() []pipeline.CardEvent {
	var evs []pipeline.CardEvent
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			var ev pipeline.CardEvent
			select {
			case ev = <-g.bus.DLRCh:
			case ev = <-g.bus.MOCh:
			case <-stop:
				return
			}
			if ev.Taken != nil {
				ev.Taken <- true
			}
			evs = append(evs, ev)
		}
	}()
	return func() []pipeline.CardEvent {
		close(stop)
		<-stopped
		return evs
	}
}

func TestReceiptOutcome(t *testing.T) {
	for _, c := range []struct {
		name     string
		parts    int
		receipts []receipt
		status   string // "" = no event yet
		errCode  string
	}{
		{"delivered", 1, []receipt{{1, "DELIVRD", false}}, "DELIVRD", "001"},
		{"unknown", 1, []receipt{{1, "UNKNOWN", false}}, "UNKNOWN", "001"},
		{"parts still open", 2, []receipt{{1, "UNKNOWN", false}}, "", ""},
		{"one part missing and the other open", 2, []receipt{{1, "UNDELIV", false}}, "UNDELIV", "001"},
		{"one part missing and the other late", 2, []receipt{{1, "UNDELIV", false}, {2, "DELIVRD", false}}, "UNDELIV", "001"},
		{"one part twice", 2, []receipt{{1, "DELIVRD", false}, {1, "DELIVRD", false}}, "", ""},
		{"all parts delivered", 2, []receipt{{1, "DELIVRD", false}, {2, "DELIVRD", false}}, "DELIVRD", "001"},
		{"one part unknown", 3, []receipt{{1, "DELIVRD", false}, {2, "UNKNOWN", false}, {3, "DELIVRD", false}}, "UNKNOWN", "002"},
		{"one part missing", 3, []receipt{{1, "UNKNOWN", false}, {2, "EXPIRED", false}, {3, "DELIVRD", false}}, "EXPIRED", "002"},
	} {
		t.Run(c.name, func(t *testing.T) {
			evs := send(t, c.parts, &fakeSMSC{}, c.receipts...)
			if c.status == "" {
				if len(evs) != 0 {
					t.Fatalf("events: %+v", evs)
				}
				return
			}
			if len(evs) != 1 || evs[0].DLRStatus != c.status || evs[0].ErrorCode != c.errCode || evs[0].MsgID != "mt" {
				t.Fatalf("events: %+v", evs)
			}
		})
	}
}

// The card's response packet settles the message: the event goes out with it,
// and the late receipt of another part adds nothing.
func TestResponsePacketSettlesMultipart(t *testing.T) {
	evs := send(t, 2, &fakeSMSC{}, receipt{2, "DELIVRD", true}, receipt{1, "UNKNOWN", false})
	if len(evs) != 1 || !evs[0].HasPoR || evs[0].DLRStatus != "DELIVRD" {
		t.Fatalf("events: %+v", evs)
	}
}

func TestSubmitFailureOutcome(t *testing.T) {
	refused := &smpp.StatusError{Command: "submit_sm", Status: smpp.StatusSysErr}
	lost := &smpp.StatusError{Command: "submit_sm", Status: smpp.StatusSysErr, ConnectionLost: true}
	noOutcome := &smpp.StatusError{Command: "submit_sm", Status: 0x400}
	for _, c := range []struct {
		name    string
		parts   int
		answers []error
		status  string
	}{
		{"refused", 1, []error{refused}, pipeline.DLRFailedSubmit},
		{"no place in the window", 1, []error{errors.New("no bound connections with available window capacity")}, pipeline.DLRFailedSubmit},
		{"no response", 1, []error{smpp.ErrResponseTimeout}, pipeline.DLRUnansweredSubmit},
		{"connection lost", 1, []error{lost}, pipeline.DLRUnansweredSubmit},
		{"outcome unknown", 1, []error{noOutcome}, pipeline.DLRUnansweredSubmit},
		{"last part refused", 2, []error{nil, refused}, pipeline.DLRFailedPartialSubmit},
		{"last part without response", 2, []error{nil, smpp.ErrResponseTimeout}, pipeline.DLRUnansweredSubmit},
		{"second of three without response", 3, []error{nil, smpp.ErrResponseTimeout}, pipeline.DLRFailedPartialSubmit},
	} {
		t.Run(c.name, func(t *testing.T) {
			evs := send(t, c.parts, &fakeSMSC{answers: c.answers})
			if len(evs) != 1 || evs[0].DLRStatus != c.status {
				t.Fatalf("events: %+v, want %s", evs, c.status)
			}
		})
	}
}

// Without a link the SMS does not leave, and says so at once. It has no stage
// outcome: it is sent when the link is back.
func TestSubmitWithoutALink(t *testing.T) {
	rec, read := stagemetricstest.New(t)
	smsc := &fakeSMSC{down: true}
	evs := sendWith(t, rec, 1, smsc)
	if len(evs) != 1 || !evs[0].NoLink || evs[0].Backpressure || evs[0].DLRStatus != pipeline.DLRFailedSubmit || smsc.n != 0 {
		t.Fatalf("events %+v, %d submits", evs, smsc.n)
	}
	got := read()
	for o, n := range got.Messages {
		if n != 0 {
			t.Errorf("%s = %d", o, n)
		}
	}
	if got.Backpressure != 0 {
		t.Errorf("back-pressure %d", got.Backpressure)
	}
}

// The serving MSC/VLR of vendor TLV 0x1402 goes out with the receipt's event.
func TestReceiptServingNode(t *testing.T) {
	g := NewInProcessGateway(smpp.Config{}, smpp.PoolConfig{}, pipeline.NewBus(testBus), fakeCoordination{}, &engines{}, nil, zaptest.NewLogger(t))
	g.smppPool = &fakeSMSC{}
	msg := pipeline.SendSMSMessage{MsgID: "mt", CardID: "card", CampaignID: "camp", Parts: []pipeline.SMSPart{{Sequence: 1, Total: 1}}}
	if err := g.HandleSendSMS(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	d := &smpp.Deliver{ESMClass: 0x04, TLVs: smpp.TLVSet{TagServingNode: []byte("491720000001")},
		Payload: []byte("id:id1 sub:001 dlvrd:001 submit date:2612101200 done date:2612101200 stat:DELIVRD err:000 text:")}
	got := workers(g)
	if err := g.deliverHandler(d); err != nil {
		t.Fatal(err)
	}
	if ev := got()[0]; ev.ServingNode != "491720000001" {
		t.Fatalf("serving node %q", ev.ServingNode)
	}
	for in, want := range map[string]string{"491720000001": "491720000001", "+49 172 0000001": "491720000001", "1234567890123456": "", "": ""} {
		if got := servingNode([]byte(in)); got != want {
			t.Errorf("servingNode(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestStageOutcomesOfSubmits(t *testing.T) {
	throttled := &smpp.StatusError{Command: "submit_sm", Status: smpp.StatusThrottled}
	queueFull := &smpp.StatusError{Command: "submit_sm", Status: smpp.StatusMsgQFull}
	sysErr := &smpp.StatusError{Command: "submit_sm", Status: smpp.StatusSysErr}
	invalid := &smpp.StatusError{Command: "submit_sm", Status: smpp.StatusSubmitFail}
	noOutcome := &smpp.StatusError{Command: "submit_sm", Status: 0x400}
	for _, c := range []struct {
		name         string
		parts        int
		answers      []error
		outcome      stagemetrics.Outcome // "" = none
		backpressure int64
	}{
		{"accepted", 1, nil, stagemetrics.Forwarded, 0},
		{"all parts accepted", 3, nil, stagemetrics.Forwarded, 0},
		{"throttled", 1, []error{throttled}, "", 1},
		{"queue full", 2, []error{nil, queueFull}, "", 1},
		{"system error", 1, []error{sysErr}, "", 1},
		{"refused for good", 1, []error{invalid}, stagemetrics.Rejected, 0},
		{"no place in the window", 1, []error{errors.New("no bound connections with available window capacity")}, "", 1},
		{"no response", 1, []error{smpp.ErrResponseTimeout}, stagemetrics.Failed, 0},
		{"outcome unknown", 1, []error{noOutcome}, stagemetrics.Failed, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			rec, read := stagemetricstest.New(t)
			events := sendWith(t, rec, c.parts, &fakeSMSC{answers: c.answers})
			got := read()
			// the worker counts failed if a back-pressured card is not sent again
			for _, e := range events {
				if e.DLRStatus != "DELIVRD" && e.Backpressure != (c.backpressure == 1) {
					t.Errorf("event %s: Backpressure %v, want %v", e.DLRStatus, e.Backpressure, c.backpressure == 1)
				}
			}
			for _, o := range stagemetrics.Outcomes {
				want := int64(0)
				if o == c.outcome {
					want = 1
				}
				if got.Messages[o] != want {
					t.Errorf("%s = %d, want %d", o, got.Messages[o], want)
				}
			}
			if got.Backpressure != c.backpressure {
				t.Errorf("back-pressure %d, want %d", got.Backpressure, c.backpressure)
			}
		})
	}
}

func TestReceiptCarriesMAPError(t *testing.T) {
	for _, c := range []struct {
		name string
		nec  []byte
		want int
	}{
		{"unknown subscriber", []byte{3, 0, 1}, 1},
		{"absent subscriber", []byte{3, 0, 27}, 27},
		{"not GSM", []byte{8, 1, 50}, 0},
		{"none", nil, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := NewInProcessGateway(smpp.Config{}, smpp.PoolConfig{}, pipeline.NewBus(testBus), fakeCoordination{}, &engines{}, nil, zaptest.NewLogger(t))
			d := &smpp.Deliver{ESMClass: 0x04, TLVs: smpp.TLVSet{},
				Payload: []byte("id:id1 sub:001 dlvrd:000 submit date:2612101200 done date:2612101200 stat:UNDELIV err:001 text:")}
			if c.nec != nil {
				d.TLVs[smpp.TagNetworkErrorCode] = c.nec
			}
			got := workers(g)
			if err := g.deliverHandler(d); err != nil {
				t.Fatal(err)
			}
			if ev := got()[0]; ev.MAPError != c.want {
				t.Fatalf("event: %+v, want MAP error %d", ev, c.want)
			}
		})
	}
}

// testBus: small channels, enough for these tests.
var testBus = pipeline.BusConfig{Events: 100, MessageLog: 100, MessageWriters: 1, CardStates: 100}

// restarted is the log of an engine that sent a message of three parts, had
// the receipts of some, and was restarted.
type restarted struct {
	fakeCoordination
	receipts []execstate.PartReceipt
}

func (restarted) FindMT(_ context.Context, id string) (*execstate.SMPPMapping, error) {
	return &execstate.SMPPMapping{MsgID: "mt", CardID: "card", CampaignID: "camp", Part: int(id[2] - '0'), Parts: 3}, nil
}
func (r restarted) PartReceipts(context.Context, string) ([]execstate.PartReceipt, error) {
	return r.receipts, nil
}
func (restarted) ActiveCampaign(context.Context, string) (string, error) { return "", nil }

// After a restart one part's receipt does not decide for the whole message.
func TestPartReceiptsAfterRestart(t *testing.T) {
	for _, c := range []struct {
		name   string
		stored []execstate.PartReceipt
		now    []receipt
		status string // "" = no event
	}{
		{"others open", nil, []receipt{{1, "DELIVRD", false}}, ""},
		{"the last one", []execstate.PartReceipt{{Part: 1, Status: "DELIVRD"}, {Part: 3, Status: "DELIVRD"}}, []receipt{{2, "DELIVRD", false}}, "DELIVRD"},
		{"one was unknown", []execstate.PartReceipt{{Part: 1, Status: "UNKNOWN"}}, []receipt{{2, "DELIVRD", false}, {3, "DELIVRD", false}}, "UNKNOWN"},
		{"one had failed", []execstate.PartReceipt{{Part: 1, Status: "UNDELIV"}}, []receipt{{2, "DELIVRD", false}, {3, "DELIVRD", false}}, "UNDELIV"},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := NewInProcessGateway(smpp.Config{}, smpp.PoolConfig{}, pipeline.NewBus(testBus), restarted{receipts: c.stored}, &engines{}, nil, zaptest.NewLogger(t))
			evs := workers(g)
			for _, r := range c.now {
				_ = g.deliverHandler(&smpp.Deliver{ESMClass: 0x04, TLVs: smpp.TLVSet{},
					Payload: []byte(fmt.Sprintf("id:id%d sub:001 dlvrd:000 submit date:2612101200 done date:2612101200 stat:%s err:000 text:", r.part, r.status))})
			}
			got := ""
			for _, ev := range evs() {
				got += ev.DLRStatus
			}
			if got != c.status {
				t.Fatalf("outcome %q, want %q", got, c.status)
			}
		})
	}
}

// A failed part whose receipt no worker took in time is reported when the SMSC
// sends that receipt again.
func TestPartReceiptThatNobodyTook(t *testing.T) {
	g := NewInProcessGateway(smpp.Config{}, smpp.PoolConfig{}, pipeline.NewBus(testBus), restarted{}, &engines{}, nil, zaptest.NewLogger(t))
	failed := &smpp.Deliver{ESMClass: 0x04, TLVs: smpp.TLVSet{},
		Payload: []byte("id:id1 sub:001 dlvrd:000 submit date:2612101200 done date:2612101200 stat:UNDELIV err:000 text:")}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := g.Deliver(ctx, failed); err == nil {
		t.Fatal("acknowledged")
	}
	evs := workers(g)
	if err := g.Deliver(context.Background(), failed); err != nil {
		t.Fatal(err)
	}
	if got := evs(); len(got) != 1 || got[0].DLRStatus != "UNDELIV" {
		t.Fatalf("events %+v", got)
	}
}

// A card that was at another engine meanwhile: the receipts that came there
// count too.
func TestPartReceiptsOfACardThatCameBack(t *testing.T) {
	log := &restarted{}
	g := NewInProcessGateway(smpp.Config{}, smpp.PoolConfig{}, pipeline.NewBus(testBus), log, &engines{}, nil, zaptest.NewLogger(t))
	evs := workers(g)
	deliver := func(part int) {
		if err := g.Deliver(context.Background(), &smpp.Deliver{ESMClass: 0x04, TLVs: smpp.TLVSet{},
			Payload: []byte(fmt.Sprintf("id:id%d sub:001 dlvrd:001 submit date:2612101200 done date:2612101200 stat:DELIVRD err:000 text:", part))}); err != nil {
			t.Fatal(err)
		}
	}
	deliver(1)
	g.ForgetCards(func(card string) bool { return card == "card" })
	log.receipts = []execstate.PartReceipt{{Part: 1, Status: "DELIVRD"}, {Part: 2, Status: "DELIVRD"}}
	deliver(3)
	if got := evs(); len(got) != 1 || got[0].DLRStatus != "DELIVRD" {
		t.Fatalf("events %+v", got)
	}
}

// stuck is a pool that keeps every submit waiting.
type stuck struct{ SMPPClient }

func (stuck) Submit(*smpp.SubmitRequest) (*smpp.SubmitResponse, error) { select {} }
func (stuck) ActiveConnections() int                                   { return 1 }
func (stuck) Close() error                                             { return nil }

// Once the links are closed nothing waits for them.
func TestSendsEndWithTheGateway(t *testing.T) {
	g := NewInProcessGateway(smpp.Config{}, smpp.PoolConfig{}, pipeline.NewBus(testBus), fakeCoordination{1}, &engines{}, nil, zaptest.NewLogger(t))
	g.smppPool = stuck{}
	evs := workers(g)
	sent := make(chan error, 2)
	send := func(id string) {
		sent <- g.HandleSendSMS(context.Background(), pipeline.SendSMSMessage{MsgID: id, CardID: "card", CampaignID: "camp", Parts: []pipeline.SMSPart{{Sequence: 1, Total: 1}}})
	}
	go send("waiting")
	time.Sleep(20 * time.Millisecond)
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	go send("queued")
	for range 2 {
		select {
		case <-sent:
		case <-time.After(5 * time.Second):
			t.Fatal("a send still waits")
		}
	}
	got := map[string]string{}
	for _, ev := range evs() {
		got[ev.MsgID] = ev.DLRStatus
	}
	if got["queued"] != pipeline.DLRFailedSubmit || got["waiting"] != pipeline.DLRUnansweredSubmit {
		t.Fatalf("events %v", got)
	}
}

type numbers map[string]string

func (n numbers) LookupCardByMSISDN(_ context.Context, msisdn string) (string, error) {
	return n[msisdn], nil
}

// A receipt or answer for another engine's card goes to that engine. The SMSC
// gets its acknowledgement only when that one took it.
func TestPassOnToTheOwner(t *testing.T) {
	receipt := func(id, from string) *smpp.Deliver {
		return &smpp.Deliver{ESMClass: 0x04, SourceAddr: from, TLVs: smpp.TLVSet{},
			Payload: []byte("id:" + id + " sub:001 dlvrd:001 submit date:2612101200 done date:2612101200 stat:DELIVRD err:000 text:")}
	}
	answer := func(from string) *smpp.Deliver { return &smpp.Deliver{SourceAddr: from, Payload: []byte{1}} }
	for _, c := range []struct {
		name    string
		d       *smpp.Deliver
		refuses int
		passed  string // to the other engine
		here    string // handled by this one
		fails   bool
	}{
		{"own receipt", receipt("id1", "100"), 0, "", "card", false},
		{"other receipt", receipt("other", "200"), 0, "other", "", false},
		{"other receipt, only the log knows the card", receipt("id2", "nobody"), 0, "logged", "", false},
		{"other receipt, its number is unknown", receipt("fresh", "nobody"), 0, "offered", "", false},
		{"own answer", answer("100"), 0, "", "card", false},
		{"other answer", answer("200"), 0, "other", "", false},
		{"the card changes its engine", answer("200"), 3, "other", "", false},
		{"nobody takes it", answer("200"), 1 << 20, "", "", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			others := &engines{mine: map[string]bool{"card": true}, refuses: c.refuses, sent: "fresh"}
			g := NewInProcessGateway(smpp.Config{}, smpp.PoolConfig{}, pipeline.NewBus(testBus), logged{}, others,
				numbers{"100": "card", "200": "other"}, zaptest.NewLogger(t))
			g.smppPool = &fakeSMSC{}
			got := workers(g)
			if err := g.HandleSendSMS(context.Background(), pipeline.SendSMSMessage{MsgID: "mt", CardID: "card", CampaignID: "camp",
				Parts: []pipeline.SMSPart{{Sequence: 1, Total: 1}}}); err != nil {
				t.Fatal(err)
			}
			if err := g.deliverHandler(c.d); (err != nil) != c.fails {
				t.Fatalf("error %v", err)
			}
			here := ""
			for _, ev := range got() {
				here += ev.CardID
			}
			if passed := strings.Join(others.passed, " "); passed != c.passed || here != c.here {
				t.Fatalf("passed on %q, here %q; want %q and %q", passed, here, c.passed, c.here)
			}
		})
	}
}

// logged is a message log that knows message id2, of a card "logged".
type logged struct{ fakeCoordination }

func (logged) FindMT(_ context.Context, id string) (*execstate.SMPPMapping, error) {
	if id == "id2" {
		return &execstate.SMPPMapping{MsgID: "mt2", CardID: "logged", CampaignID: "camp", Part: 1, Parts: 1}, nil
	}
	return nil, nil
}

// The receipt that go-smsc makes when it lost the real one: no submit date and
// no TLVs. It says that the SMS was delivered, and nothing about the card's answer.
func TestReceiptMadeByTheSMSC(t *testing.T) {
	g := NewInProcessGateway(smpp.Config{}, smpp.PoolConfig{}, pipeline.NewBus(testBus), fakeCoordination{}, &engines{}, nil, zaptest.NewLogger(t))
	g.smppPool = &fakeSMSC{}
	msg := pipeline.SendSMSMessage{MsgID: "mt", CardID: "card", CampaignID: "camp", Parts: []pipeline.SMSPart{{Sequence: 1, Total: 1}}}
	if err := g.HandleSendSMS(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	got := workers(g)
	err := g.deliverHandler(&smpp.Deliver{ESMClass: 0x04, TLVs: smpp.TLVSet{},
		Payload: []byte("id:id1 sub:001 dlvrd:001 submit date:0000000000 done date:2612311200 stat:DELIVRD err:000 text:")})
	if err != nil {
		t.Fatal(err)
	}
	evs := got()
	if len(evs) != 1 || evs[0].DLRStatus != "DELIVRD" || evs[0].HasPoR || evs[0].PayloadHex != "" || evs[0].MsgID != "mt" {
		t.Fatalf("events: %+v", evs)
	}
}
