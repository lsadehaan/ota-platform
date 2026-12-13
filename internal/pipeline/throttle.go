package pipeline

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"
)

// Throttle paces the SMS of campaigns that set throttle_sms_per_sec, and of
// all campaigns together when the SMSC link has a rate cap. The planner waits
// for a slot before it hands a card to the executor; the executor reserves
// one for each activation it raises itself (resend, next step, a queued
// card's turn) and delays that activation until its slot. Both draw from the
// same budgets, so a card is slowed down, never failed, and the campaign and
// the link as a whole stay at their rates.
//
// The rate of a campaign comes from Set (the engine reads the running
// campaigns' throttles every few seconds, and the API sets a changed one at
// once). Until Set has named a rate, the rate the caller passes is used. The
// link's cap comes from SetCap in the same way.
type Throttle struct {
	mu       sync.Mutex
	limiters map[string]*rate.Limiter // nil value: known to run without a throttle
	link     *rate.Limiter            // nil: no cap on the link
	queued   atomic.Int64
}

// NewThrottle creates an empty Throttle.
func NewThrottle() *Throttle {
	return &Throttle{limiters: make(map[string]*rate.Limiter)}
}

// burst keeps the SMS evenly spread: a tenth of a second's worth.
func burst(perSec int) int { return max(1, perSec/10) }

// setLimit points lim at perSec, creating it when nil; perSec <= 0 returns nil.
func setLimit(lim *rate.Limiter, perSec int) *rate.Limiter {
	if perSec <= 0 {
		return nil
	}
	if lim == nil {
		return rate.NewLimiter(rate.Limit(perSec), burst(perSec))
	}
	if lim.Limit() != rate.Limit(perSec) {
		lim.SetLimit(rate.Limit(perSec))
		lim.SetBurst(burst(perSec))
	}
	return lim
}

// Set sets the campaign's rate; perSec <= 0 lets it run without a throttle.
// A changed rate applies to the next slot; cards already waiting keep theirs.
func (t *Throttle) Set(campaignID string, perSec int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.limiters[campaignID] = setLimit(t.limiters[campaignID], perSec)
}

// SetCap sets the rate cap of the SMSC link, for all campaigns together;
// perSec <= 0 removes it.
func (t *Throttle) SetCap(perSec int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.link = setLimit(t.link, perSec)
}

// Cap is the link's rate cap, 0 without one.
func (t *Throttle) Cap() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.link == nil {
		return 0
	}
	return int(t.link.Limit())
}

// limitersFor returns the campaign's limiter (nil without a throttle) and the
// link's (nil without a cap). fallback is the caller's rate for the campaign,
// used when Set has not named one.
func (t *Throttle) limitersFor(campaignID string, fallback int) (campaign, link *rate.Limiter) {
	t.mu.Lock()
	defer t.mu.Unlock()
	lim, ok := t.limiters[campaignID]
	if !ok && fallback > 0 {
		lim = rate.NewLimiter(rate.Limit(fallback), burst(fallback))
		t.limiters[campaignID] = lim
	}
	return lim, t.link
}

// reserve takes the next slot of each limiter that applies and returns the
// longer wait, with the reservations to cancel if the caller gives up.
func (t *Throttle) reserve(campaignID string, fallback int) (time.Duration, []*rate.Reservation) {
	campaign, link := t.limitersFor(campaignID, fallback)
	var d time.Duration
	var rs []*rate.Reservation
	for _, lim := range []*rate.Limiter{campaign, link} {
		if lim == nil {
			continue
		}
		r := lim.Reserve()
		rs = append(rs, r)
		d = max(d, r.Delay())
	}
	return d, rs
}

// Wait blocks until the campaign may send one more SMS. fallback is the
// campaign's rate as the caller knows it (<= 0: none).
func (t *Throttle) Wait(ctx context.Context, campaignID string, fallback int) error {
	d, rs := t.reserve(campaignID, fallback)
	if d == 0 {
		return nil
	}
	t.queued.Add(1)
	defer t.queued.Add(-1)
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		for _, r := range rs {
			r.Cancel()
		}
		return ctx.Err()
	}
}

// Reserve takes the campaign's next slot and returns how long to wait for it.
// The card counts as queued until then.
func (t *Throttle) Reserve(campaignID string, fallback int) time.Duration {
	d, _ := t.reserve(campaignID, fallback)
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
	t.mu.Unlock()
}
