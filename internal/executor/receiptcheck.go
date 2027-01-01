package executor

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"ota-platform/internal/execstate"
	"ota-platform/internal/msgid"
	"ota-platform/internal/pipeline"
)

// SMSLocator finds out where the SMS of a message are (the SMPP gateway).
type SMSLocator interface {
	Where(ctx context.Context, msgID string) pipeline.SMSPlace
}

// A receipt that is overdue says nothing as long as the SMS waits: in the
// engine, or in the SMSC for its first attempt or for a phone that is switched
// off. So the time limit for it runs from when the SMS was first found on its
// way. receiptChecks looks, for the cards that wait for a receipt longer than
// the limit.
type receiptChecks struct {
	locator SMSLocator
	limit   time.Duration
	expired func(OverdueCard) // the time is up
	count   metric.Int64Counter
	slots   chan struct{} // questions in progress

	mu    sync.Mutex
	cards map[string]*receiptCheck // by campaign and card
	first int                      // of the overdue cards, where to begin: the others were not asked about last time
}

type receiptCheck struct {
	msgID, campaignID string
	busy              bool
	next              time.Time     // when to look again
	wait              time.Duration // between two looks at an SMS that waits for the phone
	onItsWay          time.Time     // since when it is not waiting any more
	phone             bool          // it waits for the phone
	seen              bool          // in the last list of overdue cards
	unknown           bool          // the SMSC did not know it the last time
}

const (
	receiptQuestions = 16 // at a time
	askAgainAfter    = 10 * time.Second
	longestWait      = 15 * time.Minute
)

func newReceiptChecks(l SMSLocator, limit time.Duration, expired func(OverdueCard)) *receiptChecks {
	n, _ := otel.Meter("ota-engine").Int64Counter("ota.receipt_checks",
		metric.WithDescription("SMS without a receipt after the time limit, by where they were (place)"))
	return &receiptChecks{locator: l, limit: limit, expired: expired, count: n, slots: make(chan struct{}, receiptQuestions),
		cards: map[string]*receiptCheck{}}
}

// look goes through the cards that wait for a receipt longer than the limit.
// It does not wait for the SMSC.
func (r *receiptChecks) look(ctx context.Context, overdue []OverdueCard, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	from, full := 0, false
	if len(overdue) > 0 {
		from = r.first % len(overdue)
	}
	for i := range overdue {
		i = (from + i) % len(overdue)
		o := overdue[i]
		key := o.CampaignID + "/" + o.CardID
		c := r.cards[key]
		if c == nil || c.msgID != o.MsgID {
			c = &receiptCheck{msgID: o.MsgID, campaignID: o.CampaignID}
			r.cards[key] = c
		}
		c.seen = true
		if full || c.busy || now.Before(c.next) {
			continue
		}
		select {
		case r.slots <- struct{}{}:
		default:
			full, r.first = true, i // next time
			continue
		}
		c.busy = true
		go func() {
			place := r.locator.Where(ctx, o.MsgID)
			<-r.slots
			r.count.Add(ctx, 1, metric.WithAttributes(attribute.String("place", place.String())))
			if ctx.Err() == nil && r.settle(c, place, time.Now()) {
				r.expired(o)
			}
		}()
	}
	for key, c := range r.cards {
		if !c.seen && !c.busy {
			delete(r.cards, key) // it has its receipt
		}
		c.seen = false
	}
}

// settle notes where the SMS is and says whether its time is up.
func (r *receiptChecks) settle(c *receiptCheck, place pipeline.SMSPlace, now time.Time) (up bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c.busy, c.phone = false, place == pipeline.PlaceSMSCRetry
	tooOld := false
	if id, err := uuid.Parse(c.msgID); err != nil || now.Sub(msgid.Time(id)) > execstate.MessageLife {
		place, tooOld = pipeline.PlaceUnknown, true // a receipt would not be recognised any more
	}
	if place != pipeline.PlaceUnknown && place != pipeline.PlaceNotAnswered {
		c.unknown = false
	}
	switch place {
	case pipeline.PlaceEngine, pipeline.PlaceSMSCQueue:
		c.onItsWay, c.next = time.Time{}, now.Add(r.limit)
		return false
	case pipeline.PlaceSMSCRetry:
		c.wait = min(max(2*c.wait, r.limit), max(longestWait, r.limit))
		c.onItsWay, c.next = time.Time{}, now.Add(c.wait)
		return false
	case pipeline.PlaceUnknown:
		// It can have left a moment ago and not be in the message log yet.
		if !c.unknown && !tooOld {
			c.unknown, c.next = true, now.Add(askAgainAfter)
			return false
		}
	case pipeline.PlaceNotAnswered:
		c.next = now.Add(askAgainAfter)
		return false
	case pipeline.PlaceNetwork, pipeline.PlaceEnded:
		if c.onItsWay.IsZero() {
			c.onItsWay = now
		}
		if left := r.limit - now.Sub(c.onItsWay); left > 0 {
			c.next = now.Add(left)
			return false
		}
	}
	c.next = now.Add(sweepRepeat) // should the event get lost
	return true
}

// waitingForPhone counts, by campaign, the cards whose SMS waits in the SMSC
// because the phone could not be reached.
func (r *receiptChecks) waitingForPhone() map[string]int {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]int{}
	for _, c := range r.cards {
		if c.phone {
			out[c.campaignID]++
		}
	}
	return out
}
