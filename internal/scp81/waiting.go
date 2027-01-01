package scp81

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"gorm.io/gorm"

	"ota-platform/internal/msgid"
)

// Cards that were sent a trigger and have not connected. Most connect within
// seconds, and until then a place for a session is kept for them. Who is late
// gives it back: some never connect, and the time limit for that is long. Late
// cards still can come, all at once at worst, so there is a limit for them too,
// MaxWaiting. It no longer counts a card whose SMS must be waiting for the phone.

// stage is how a card that was sent a trigger counts.
type stage uint8

const (
	expected stage = iota // keeps a place for its session
	late                  // has no place, counts for MaxWaiting
	overdue               // its phone is off, counts for nothing
	gone                  // not waiting any more
)

// The time in which cards connect is learned from those that did.
const (
	connectSamples  = 200              // the last ones
	connectEnough   = 20               // with fewer, connectUnknown counts
	connectUnknown  = 30 * time.Second // the time before anything is known
	connectShortest = time.Second
)

// waiting has the cards between trigger and connection. Called with Manager.mu held.
type waiting struct {
	byCard map[string]*pending
	queue  [overdue][]*pending // expected and late cards, oldest trigger first; some are gone
	count  [gone]int

	times []time.Duration // from trigger to connection, a ring
	next  int
	usual time.Duration // in which nearly all connect
}

func newWaiting() waiting { return waiting{byCard: map[string]*pending{}, usual: connectUnknown} }

// add notes that the card was sent a trigger.
func (w *waiting) add(p *pending) {
	w.drop(p.cardID)
	w.byCard[p.cardID] = p
	p.stage = expected
	w.count[expected]++
	w.queue[expected] = append(w.queue[expected], p)
}

// drop ends the waiting of the card.
func (w *waiting) drop(cardID string) {
	if p := w.byCard[cardID]; p != nil {
		delete(w.byCard, cardID)
		w.count[p.stage]--
		p.stage = gone
	}
}

// connected ends the waiting of a card that connected.
func (w *waiting) connected(p *pending, now time.Time) {
	// The time says nothing when its phone was off, or may have been (recall).
	counts := w.byCard[p.cardID] == p && p.stage != overdue
	w.drop(p.cardID)
	if !counts {
		return
	}
	if len(w.times) < connectSamples {
		w.times = append(w.times, 0)
	}
	w.times[w.next] = now.Sub(p.created)
	w.next = (w.next + 1) % connectSamples
	if n := len(w.times); n >= connectEnough && w.next%10 == 0 {
		s := slices.Sorted(slices.Values(w.times))
		w.usual = max(s[n*95/100]*5/4, connectShortest)
	}
}

// age moves the cards on whose time is up: late after the usual time to
// connect, overdue after limit.
func (w *waiting) age(now time.Time, limit time.Duration) {
	for from, after := range [overdue]time.Duration{expected: min(w.usual, limit), late: limit} {
		q := w.queue[from]
		i := 0
		for ; i < len(q) && (q[i].stage != stage(from) || now.Sub(q[i].created) >= after); i++ {
			p := q[i]
			if p.stage == gone {
				continue
			}
			w.count[from]--
			p.stage++
			w.count[p.stage]++
			if p.stage == late {
				w.queue[late] = append(w.queue[late], p)
			}
		}
		if w.queue[from] = q[i:]; i == len(q) {
			w.queue[from] = nil
		}
	}
}

// released has the cards whose trigger was given up, or got its session,
// in the last one to two minutes: recall can still find it until that is stored.
type released struct {
	now, before map[string]struct{}
	turned      time.Time
}

func newReleased() released { return released{now: map[string]struct{}{}, turned: time.Now()} }

func (r *released) add(cardID string) { r.now[cardID] = struct{}{} }

func (r *released) has(cardID string) bool {
	_, a := r.now[cardID]
	_, b := r.before[cardID]
	return a || b
}

func (r *released) drop(cardID string) {
	delete(r.now, cardID)
	delete(r.before, cardID)
}

func (r *released) forget(gone func(cardID string) bool) {
	for _, m := range []map[string]struct{}{r.now, r.before} {
		maps.DeleteFunc(m, func(id string, _ struct{}) bool { return gone(id) })
	}
}

func (r *released) age(now time.Time) {
	if now.Sub(r.turned) >= time.Minute {
		r.before, r.now, r.turned = r.now, map[string]struct{}{}, now
	}
}

// Waited is the trigger that a card waits for, as the executor knows it.
type Waited struct {
	CampaignID, MsgID string
	Attempt           int // from 0
}

// SetWaited tells how the manager learns what trigger a card was sent that it
// does not know: before a restart, or by another engine. enter keeps a card with
// this engine until leave is called, and is false if it is not here. fence fails if
// the database says so, and keeps the card here until tx ends. Call it before Run.
func (m *Manager) SetWaited(f func(ctx context.Context, cardID string) *Waited, enter func(cardID string) (leave func(), ok bool), fence func(tx *gorm.DB, cardID string) error) {
	m.waited, m.enter, m.fence = f, enter, fence
}

// recall returns the trigger the card was sent if this engine has forgotten it
// or never knew it, nil if there is none or it had its session.
func (m *Manager) recall(ctx context.Context, cardID string) (*pending, error) {
	t := m.waited(ctx, cardID)
	if t == nil {
		return nil, nil
	}
	id, err := uuid.Parse(t.MsgID)
	if err != nil {
		return nil, err
	}
	had, err := m.store.hadSession(ctx, cardID, t.MsgID)
	if err != nil || had {
		return nil, err
	}
	plan, err := m.planFor(ctx, t.CampaignID)
	if errors.Is(err, errNoPlan) {
		return nil, nil // the card connected by itself while it waits for an answer by SMS
	}
	if err != nil {
		return nil, err
	}
	return &pending{campaignID: t.CampaignID, cardID: cardID, msgID: t.MsgID, attempt: t.Attempt + 1, plan: plan, created: msgid.Time(id)}, nil
}

// RegisterMetrics shows how many cards are where.
func (m *Manager) RegisterMetrics(meter metric.Meter) error {
	cards, err := meter.Int64ObservableGauge("ota.scp81.cards",
		metric.WithDescription("Cards of SCP81 campaigns by state: in_line (no trigger yet), expected, late, phone_off, session"))
	if err != nil {
		return err
	}
	usual, err := meter.Float64ObservableGauge("ota.scp81.connect_time", metric.WithUnit("s"),
		metric.WithDescription("Time from trigger to connection that a place for the session is kept"))
	if err != nil {
		return err
	}
	_, err = meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.waiting.age(time.Now(), m.cfg.AnswerTimeout)
		c := m.waiting.count
		for name, n := range map[string]int{"in_line": len(m.line), "expected": c[expected], "late": c[late], "phone_off": c[overdue], "session": len(m.sessions)} {
			o.ObserveInt64(cards, int64(n), metric.WithAttributes(attribute.String("state", name)))
		}
		o.ObserveFloat64(usual, m.waiting.usual.Seconds())
		return nil
	}, cards, usual)
	return err
}
