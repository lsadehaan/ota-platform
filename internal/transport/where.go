package transport

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/idnteq/go-smsc/smpp"
	"go.uber.org/zap"

	"ota-platform/internal/execstate"
	"ota-platform/internal/pipeline"
)

// tagWaiting in a query_sm_resp of go-smsc: the message was tried and waits for
// its next attempt or for its phone (docs/load-signal.md there).
const tagWaiting smpp.Tag = 0x1404

// sentParts are the SMSC's ids of the SMS of a message that have no receipt yet.
type sentParts struct {
	cardID string
	at     time.Time

	// whole is false if earlier SMS are missing here: the card was with another
	// engine while they were sent (ForgetCards). The message log has them.
	whole bool

	mu  sync.Mutex
	ids map[int]string // by part
}

func (g *InProcessGateway) noteSent(msg *pipeline.SendSMSMessage, part int, smppID string, first bool) {
	v, _ := g.sent.LoadOrStore(msg.MsgID, &sentParts{cardID: msg.CardID, at: time.Now(), whole: first, ids: map[int]string{}})
	s := v.(*sentParts)
	s.mu.Lock()
	s.ids[part] = smppID
	s.mu.Unlock()
}

// noteReceipt takes an SMS with a receipt out.
func (g *InProcessGateway) noteReceipt(m *execstate.SMPPMapping) {
	v, ok := g.sent.Load(m.MsgID)
	if !ok {
		return
	}
	s := v.(*sentParts)
	s.mu.Lock()
	delete(s.ids, max(m.Part, 1))
	empty := len(s.ids) == 0
	s.mu.Unlock()
	if empty && !g.outbox.Has(m.MsgID) {
		g.sent.Delete(m.MsgID)
	}
}

// left notes that the message is not in the engine any more.
func (g *InProcessGateway) left(msgID string) {
	g.outbox.Done(msgID)
	v, ok := g.sent.Load(msgID)
	if !ok {
		return
	}
	s := v.(*sentParts)
	s.mu.Lock()
	empty := len(s.ids) == 0
	s.mu.Unlock()
	if empty { // the receipts were faster
		g.sent.Delete(msgID)
	}
}

// outstanding returns the SMSC's ids of the message's SMS without a receipt:
// from memory, or from the message log after a restart.
func (g *InProcessGateway) outstanding(ctx context.Context, msgID string) ([]string, error) {
	if v, ok := g.sent.Load(msgID); ok {
		s := v.(*sentParts)
		s.mu.Lock()
		defer s.mu.Unlock()
		ids := slices.Collect(maps.Values(s.ids))
		if s.whole {
			return ids, nil
		}
		earlier, err := g.coordination.Outstanding(ctx, msgID)
		ids = append(ids, earlier...)
		slices.Sort(ids)
		return slices.Compact(ids), err
	}
	return g.coordination.Outstanding(ctx, msgID)
}

// Where finds out where the SMS of a message are. One that waits decides, as the
// card needs all of them. Otherwise one on its way, or one that could not be
// asked about.
func (g *InProcessGateway) Where(ctx context.Context, msgID string) pipeline.SMSPlace {
	if g.outbox.Has(msgID) {
		return pipeline.PlaceEngine
	}
	// The engine that had the card before may still have all or some of them.
	held, err := g.owners.Holds(ctx, msgID)
	switch {
	case held:
		return pipeline.PlaceEngine
	case err != nil:
		g.logger.Warn("ask the other engines for a message", zap.String("msg_id", msgID), zap.Error(err))
		return pipeline.PlaceNotAnswered
	}
	ids, err := g.outstanding(ctx, msgID)
	if err != nil {
		g.logger.Warn("read the SMSC ids of a message", zap.String("msg_id", msgID), zap.Error(err))
		return pipeline.PlaceNotAnswered
	}
	rank := [...]pipeline.SMSPlace{pipeline.PlaceUnknown, pipeline.PlaceEnded, pipeline.PlaceNetwork, pipeline.PlaceNotAnswered}
	best := 0
	for _, id := range ids {
		p := g.ask(id)
		if p == pipeline.PlaceSMSCQueue || p == pipeline.PlaceSMSCRetry {
			return p
		}
		for i, r := range rank {
			if r == p {
				best = max(best, i)
			}
		}
	}
	return rank[best]
}

func (g *InProcessGateway) ask(smppID string) pipeline.SMSPlace {
	r, err := g.smppPool.QuerySM(smppID)
	var se *smpp.StatusError
	switch {
	case errors.As(err, &se) && !se.ConnectionLost && (se.Status == smpp.StatusQueryFail || se.Status == smpp.StatusInvMsgID || se.Status == smpp.StatusInvCmdID):
		return pipeline.PlaceUnknown
	case err != nil:
		return pipeline.PlaceNotAnswered
	}
	_, waits := r.TLVs[tagWaiting]
	switch {
	case waits:
		return pipeline.PlaceSMSCRetry
	case r.MessageState == smpp.MsgStateScheduled:
		return pipeline.PlaceSMSCQueue
	case r.MessageState == smpp.MsgStateEnRoute, r.MessageState == smpp.MsgStateAccepted:
		return pipeline.PlaceNetwork
	}
	return pipeline.PlaceEnded
}
