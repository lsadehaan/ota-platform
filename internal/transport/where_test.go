package transport

import (
	"context"
	"errors"
	"testing"

	"go.uber.org/zap/zaptest"

	"github.com/idnteq/go-smsc/smpp"
	"ota-platform/internal/pipeline"
)

// asked is an SMSC that answers query_sm.
type asked struct {
	fakeSMSC
	state map[string]*smpp.QuerySMResponse
	err   error
}

func (a *asked) QuerySM(id string) (*smpp.QuerySMResponse, error) {
	if r := a.state[id]; r != nil {
		return r, nil
	}
	return nil, a.err
}

func TestWhere(t *testing.T) {
	waits := smpp.TLVSet{}
	waits.SetUint8(tagWaiting, 1)
	scheduled := &smpp.QuerySMResponse{MessageState: smpp.MsgStateScheduled}
	enroute := &smpp.QuerySMResponse{MessageState: smpp.MsgStateEnRoute}
	held := &smpp.QuerySMResponse{MessageState: smpp.MsgStateEnRoute, TLVs: waits}
	ended := &smpp.QuerySMResponse{MessageState: smpp.MsgStateDelivered}
	refused := &smpp.StatusError{Status: smpp.StatusQueryFail}
	for _, c := range []struct {
		name string
		one  *smpp.QuerySMResponse
		two  *smpp.QuerySMResponse
		err  error
		want pipeline.SMSPlace
	}{
		{"both on their way", enroute, enroute, nil, pipeline.PlaceNetwork},
		{"one not tried yet", enroute, scheduled, nil, pipeline.PlaceSMSCQueue},
		{"one waits for the phone", ended, held, nil, pipeline.PlaceSMSCRetry},
		{"one ended", ended, enroute, nil, pipeline.PlaceNetwork},
		{"both ended", ended, ended, nil, pipeline.PlaceEnded},
		{"not known", nil, nil, refused, pipeline.PlaceUnknown},
		{"link lost", nil, ended, &smpp.StatusError{Status: smpp.StatusSysErr, ConnectionLost: true}, pipeline.PlaceNotAnswered},
		{"too many questions", nil, nil, &smpp.StatusError{Status: smpp.StatusThrottled}, pipeline.PlaceNotAnswered},
		{"no answer", nil, nil, errors.New("timeout"), pipeline.PlaceNotAnswered},
	} {
		t.Run(c.name, func(t *testing.T) {
			others := &engines{}
			g := NewInProcessGateway(smpp.Config{}, smpp.PoolConfig{}, pipeline.NewBus(testBus), fakeCoordination{}, others, nil, zaptest.NewLogger(t))
			g.smppPool = &asked{err: c.err, state: map[string]*smpp.QuerySMResponse{"id1": c.one, "id2": c.two}}
			msg := pipeline.SendSMSMessage{MsgID: "mt", CardID: "card", CampaignID: "camp",
				Parts: []pipeline.SMSPart{{Sequence: 1}, {Sequence: 2}}}
			g.outbox.Add("mt", "camp", 2)
			if p := g.Where(context.Background(), "mt"); p != pipeline.PlaceEngine {
				t.Errorf("before it is sent: %v", p)
			}
			if err := g.HandleSendSMS(context.Background(), msg); err != nil {
				t.Fatal(err)
			}
			if p := g.Where(context.Background(), "mt"); p != c.want {
				t.Errorf("%v, want %v", p, c.want)
			}
			others.holds = "other"
			if p := g.Where(context.Background(), "other"); p != pipeline.PlaceEngine {
				t.Errorf("another engine still has it: %v", p)
			}
			others.holds = "mt"
			if p := g.Where(context.Background(), "mt"); p != pipeline.PlaceEngine {
				t.Errorf("another engine has the rest of it: %v", p)
			}
			others.silent = true
			if p := g.Where(context.Background(), "mt"); p != pipeline.PlaceNotAnswered {
				t.Errorf("another engine does not answer: %v", p)
			}
		})
	}
}

// statusOf lets a campaign have any status.
type statusOf struct {
	fakeCoordination
	status string
}

func (s statusOf) GetCampaignStatus(context.Context, string) (string, error) { return s.status, nil }

// What waited in the queue is not sent once nobody wants it.
func TestNotSentAnyMore(t *testing.T) {
	for _, c := range []struct {
		name   string
		status string
		others *engines
		sent   int
	}{
		{"running", "running", &engines{}, 2},
		{"paused", "paused", &engines{}, 2}, // the card waits for its answer
		{"aborted", "aborted", &engines{}, 0},
		{"another engine waits for it", "running", &engines{mine: map[string]bool{}}, 2},
		{"another engine gave up", "running", &engines{mine: map[string]bool{}, gaveUp: true}, 0},
		{"the card gave up", "running", &engines{gaveUp: true}, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := NewInProcessGateway(smpp.Config{}, smpp.PoolConfig{}, pipeline.NewBus(testBus), statusOf{fakeCoordination{2}, c.status}, c.others, nil, zaptest.NewLogger(t))
			smsc := &fakeSMSC{}
			g.smppPool = smsc
			g.outbox.Add("mt", "camp", 2)
			if err := g.HandleSendSMS(context.Background(), pipeline.SendSMSMessage{MsgID: "mt", CardID: "card", CampaignID: "camp",
				Parts: []pipeline.SMSPart{{Sequence: 1}, {Sequence: 2}}}); err != nil {
				t.Fatal(err)
			}
			if smsc.n != c.sent || g.outbox.Has("mt") {
				t.Errorf("%d SMS sent, want %d; still in the engine: %v", smsc.n, c.sent, g.outbox.Has("mt"))
			}
		})
	}
}

// inLog is a coordination with SMSC ids in the message log.
type inLog struct {
	fakeCoordination
	ids []string
}

func (l inLog) Outstanding(context.Context, string) ([]string, error) { return l.ids, nil }

// The card went to another engine and came back while its message was sent: what
// is still known of it here is only its end.
func TestOutstandingAfterTheCardWasAway(t *testing.T) {
	g := NewInProcessGateway(smpp.Config{}, smpp.PoolConfig{}, pipeline.NewBus(testBus), inLog{fakeCoordination{3}, []string{"one", "two", "three"}}, &engines{}, nil, zaptest.NewLogger(t))
	msg := pipeline.SendSMSMessage{MsgID: "mt", CardID: "card"}
	g.noteSent(&msg, 1, "one", true)
	if ids, _ := g.outstanding(context.Background(), "mt"); len(ids) != 1 {
		t.Errorf("before: %v", ids)
	}
	g.ForgetCards(func(string) bool { return true })
	g.noteSent(&msg, 3, "three", false)
	if ids, _ := g.outstanding(context.Background(), "mt"); len(ids) != 3 {
		t.Errorf("after: %v, want all three", ids)
	}
}
