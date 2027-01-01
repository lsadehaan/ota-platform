package pipeline

import (
	"context"
	"math"
	"sync"
	"sync/atomic"
	"time"
)

// Throttle paces the SMS of campaigns that set throttle_sms_per_sec, and of
// all campaigns together when the SMSC link has a rate cap. The planner waits
// for a slot before it hands a card to the executor; the executor reserves
// one for each activation it raises itself (resend, next step, a queued
// card's turn) and delays that activation until its slot. Both draw from the
// same budgets, so a card is slowed down, never failed, and the campaign and
// the link as a whole stay at their rates.
//
// A command that does not fit in one SMS takes a slot for each of its SMS. How
// many is estimated when the executor reads the campaign (ExpectParts) and known
// when it builds the first one (SetParts); before, it counts as one. Where cards
// differ, the longest counts for all of them, so the rate is kept and not always
// reached.
//
// The rate of a campaign comes from Set (the engine reads the running
// campaigns' throttles every few seconds, and the API sets a changed one at
// once). Until Set has named a rate, the rate the caller passes is used. The
// link's cap comes from SetCap in the same way.
//
// Several engines share the rates: each paces its own cards at its part of them
// (SetPart). The cards are spread evenly over the engines' parts, and the parts
// never add up to more than 1, so together they keep to the rate.
type Throttle struct {
	mu       sync.Mutex
	part     float64
	limiters map[string]*pace             // nil value: known to run without a throttle
	parts    map[string]map[int]stepParts // by campaign and step
	link     *pace                        // nil: no cap on the link
	wire     *pace                        // the same rate for the SMS as they leave (WaitWire)
	wires    map[string]*pace             // the campaigns' rates for their SMS as they leave (TakeWire)
	changed  chan struct{}                // closed when a rate changes
	queued   atomic.Int64
}

// pace is a rate and this engine's place in it. Slots are numbered: slot n
// comes when the clock, which runs at the engine's part of the rate, reaches n.
// A change of the rate changes how fast the clock runs, and nothing for those
// that already have a slot.
type pace struct {
	perSec int
	rate   float64 // per second, this engine's part
	clock  float64 // at the time at
	at     time.Time
	last   float64 // the last slot given out
}

func (p *pace) now() float64 { return p.clock + p.rate*time.Since(p.at).Seconds() }

// next gives out n slots and returns the first: the SMS of one command leave
// together, and the next one waits for all of them. After a pause a tenth of a
// second's worth of slots is free at once, so the SMS stay evenly spread.
func (p *pace) next(n int) float64 {
	slot := max(p.last+1, p.now()-max(1, math.Floor(p.rate/10))+1)
	p.last = slot + float64(n-1)
	return slot
}

// until is how long the slot is away.
func (p *pace) until(slot float64) time.Duration {
	return max(0, time.Duration((slot-p.now())/p.rate*float64(time.Second)))
}

// NewThrottle creates an empty Throttle.
func NewThrottle() *Throttle {
	return &Throttle{part: 1, limiters: make(map[string]*pace), parts: make(map[string]map[int]stepParts),
		wires: make(map[string]*pace), changed: make(chan struct{})}
}

// set points p at perSec, creating it when nil; perSec <= 0 returns nil. The
// caller holds t.mu.
func (t *Throttle) set(p *pace, perSec int) *pace {
	rate := float64(perSec) * t.part
	switch {
	case perSec <= 0:
		if p != nil {
			t.wake()
		}
		return nil
	case p == nil:
		return &pace{perSec: perSec, rate: rate, at: time.Now(), last: math.Inf(-1)}
	case p.rate != rate:
		p.clock, p.at = p.now(), time.Now()
		p.perSec, p.rate = perSec, rate
		t.wake()
	}
	return p
}

// wake lets those that wait for a slot ask again how long.
func (t *Throttle) wake() {
	close(t.changed)
	t.changed = make(chan struct{})
}

// SetPart sets this engine's part of every rate, from 0 to 1.
func (t *Throttle) SetPart(part float64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	// With no cards nothing is sent; a rate of 0 would wait for ever.
	t.part = max(part, 1.0/1024)
	for _, m := range []map[string]*pace{t.limiters, t.wires} {
		for _, p := range m {
			if p != nil {
				t.set(p, p.perSec)
			}
		}
	}
	if t.link != nil {
		t.set(t.link, t.link.perSec)
		t.set(t.wire, t.wire.perSec)
	}
}

// Set sets the campaign's rate; perSec <= 0 lets it run without a throttle.
func (t *Throttle) Set(campaignID string, perSec int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.limiters[campaignID] = t.set(t.limiters[campaignID], perSec)
	t.wires[campaignID] = t.set(t.wires[campaignID], perSec)
}

// SetCap sets the rate cap of the SMSC link, for all campaigns together;
// perSec <= 0 removes it.
func (t *Throttle) SetCap(perSec int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.link, t.wire = t.set(t.link, perSec), t.set(t.wire, perSec)
}

// Cap is the link's rate cap, 0 without one.
func (t *Throttle) Cap() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.link == nil {
		return 0
	}
	return t.link.perSec
}

// stepParts is how many SMS the command of a step has.
type stepParts struct {
	n     int
	built bool // false: an estimate
}

// ExpectParts gives an estimate of the SMS of a step's command, which counts
// until the first one is built.
func (t *Throttle) ExpectParts(campaignID string, step, n int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.parts[campaignID][step]; !ok {
		t.setParts(campaignID, step, stepParts{n: n})
	}
}

// SetParts says how many SMS the command of a campaign's step has for a card.
func (t *Throttle) SetParts(campaignID string, step, n int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if p := t.parts[campaignID][step]; !p.built || n > p.n {
		t.setParts(campaignID, step, stepParts{n: n, built: true})
	}
}

// setParts is called with t.mu held.
func (t *Throttle) setParts(campaignID string, step int, p stepParts) {
	if t.parts[campaignID] == nil {
		t.parts[campaignID] = map[int]stepParts{}
	}
	t.parts[campaignID][step] = p
}

// ticket is a slot in the campaign's rate and one in the link's.
type ticket struct {
	campaignID     string
	campaign, link *pace // nil: no limit when the ticket was taken
	slot, linkSlot float64
}

// take takes the next slots for the step's command, of each rate that applies. fallback is the caller's
// rate for the campaign, used when Set has not named one.
func (t *Throttle) take(campaignID string, step, fallback int) ticket {
	t.mu.Lock()
	defer t.mu.Unlock()
	campaign, ok := t.limiters[campaignID]
	if !ok && fallback > 0 {
		campaign = t.set(nil, fallback)
		t.limiters[campaignID] = campaign
	}
	n := max(1, t.parts[campaignID][step].n)
	k := ticket{campaignID: campaignID, campaign: campaign, link: t.link}
	if k.campaign != nil {
		k.slot = k.campaign.next(n)
	}
	if k.link != nil {
		k.linkSlot = k.link.next(n)
	}
	return k
}

// wait is how long the ticket's slots are away, and what tells that a rate
// changed. A rate that was removed no longer counts.
func (t *Throttle) wait(k ticket) (time.Duration, <-chan struct{}) {
	t.mu.Lock()
	defer t.mu.Unlock()
	var d time.Duration
	if k.campaign != nil && t.limiters[k.campaignID] == k.campaign {
		d = k.campaign.until(k.slot)
	}
	if k.link != nil && t.link == k.link {
		d = max(d, k.link.until(k.linkSlot))
	}
	return d, t.changed
}

// Wait blocks until the campaign may send the command of a step to one more card. fallback is the
// campaign's rate as the caller knows it (<= 0: none).
func (t *Throttle) Wait(ctx context.Context, campaignID string, step, fallback int) error {
	k := t.take(campaignID, step, fallback)
	d, changed := t.wait(k)
	if d == 0 {
		return nil
	}
	t.queued.Add(1)
	defer t.queued.Add(-1)
	for d > 0 {
		timer := time.NewTimer(d)
		select {
		case <-timer.C:
			return nil
		case <-changed:
			timer.Stop()
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err() // its slot stays empty
		}
		d, changed = t.wait(k)
	}
	return nil
}

// WaitWire returns when one SMS may leave under the link's cap. Cards get their
// slots long before; should their SMS pile up behind a full SMSC, they do not
// all leave at once when it takes some again. It returns false when stop is
// closed.
func (t *Throttle) WaitWire(stop <-chan struct{}) bool {
	t.mu.Lock()
	wire := t.wire
	if wire == nil {
		t.mu.Unlock()
		return true
	}
	slot := wire.next(1)
	t.mu.Unlock()
	return t.sleep(wire, slot, func() *pace { return t.wire }, stop)
}

// TakeWire is WaitWire for the rate of one campaign, for the n SMS of a command.
// It does not wait, as others would wait with it: it returns nil if they may leave
// now, and else what waits until they may.
func (t *Throttle) TakeWire(campaignID string, n int) (wait func(stop <-chan struct{}) bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	wire := t.wires[campaignID]
	if wire == nil {
		return nil
	}
	slot := wire.next(max(1, n))
	if wire.until(slot) == 0 {
		return nil
	}
	return func(stop <-chan struct{}) bool {
		return t.sleep(wire, slot, func() *pace { return t.wires[campaignID] }, stop)
	}
}

// sleep waits for the slot of p, or until the rate is no longer p. It returns
// false when stop is closed.
func (t *Throttle) sleep(p *pace, slot float64, now func() *pace, stop <-chan struct{}) bool {
	for {
		t.mu.Lock()
		d, changed := time.Duration(0), t.changed
		if now() == p {
			d = p.until(slot)
		}
		t.mu.Unlock()
		if d == 0 {
			return true
		}
		timer := time.NewTimer(d)
		select {
		case <-timer.C:
			return true
		case <-changed:
		case <-stop:
			timer.Stop()
			return false
		}
		timer.Stop()
	}
}

// Reserve takes the campaign's next slots for the command of a step and returns how long to wait for it.
// The card counts as queued until then.
func (t *Throttle) Reserve(campaignID string, step, fallback int) time.Duration {
	d, _ := t.wait(t.take(campaignID, step, fallback))
	if d > 0 {
		t.queued.Add(1)
		time.AfterFunc(d, func() { t.queued.Add(-1) })
	}
	return d
}

// Queued is the number of SMS held back by a throttle right now.
func (t *Throttle) Queued() int64 { return t.queued.Load() }

// Forget drops the campaign's limiter (the campaign ended).
func (t *Throttle) Forget(campaignID string) {
	t.mu.Lock()
	delete(t.limiters, campaignID)
	delete(t.wires, campaignID)
	delete(t.parts, campaignID)
	t.mu.Unlock()
}
