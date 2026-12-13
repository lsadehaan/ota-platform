package pipeline

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"
)

// Throttle paces the SMS of campaigns that set throttle_sms_per_sec. The
// planner waits for a slot before it hands a card to the executor; the
// executor reserves one for each activation it raises itself (resend, next
// step, a queued card's turn) and delays that activation until its slot. Both
// draw from the same budget per campaign, so a card is slowed down, never
// failed, and the campaign as a whole stays at its rate.
//
// The rate of a campaign comes from Set (the engine reads the running
// campaigns' throttles every few seconds, and the API sets a changed one at
// once). Until Set has named a rate, the rate the caller passes is used.
type Throttle struct {
	mu       sync.Mutex
	limiters map[string]*rate.Limiter // nil value: known to run without a throttle
	queued   atomic.Int64
}

// NewThrottle creates an empty Throttle.
func NewThrottle() *Throttle {
	return &Throttle{limiters: make(map[string]*rate.Limiter)}
}

// burst keeps the SMS evenly spread: a tenth of a second's worth.
func burst(perSec int) int { return max(1, perSec/10) }

// Set sets the campaign's rate; perSec <= 0 lets it run without a throttle.
// A changed rate applies to the next slot; cards already waiting keep theirs.
func (t *Throttle) Set(campaignID string, perSec int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if perSec <= 0 {
		t.limiters[campaignID] = nil
		return
	}
	if lim := t.limiters[campaignID]; lim != nil {
		if lim.Limit() != rate.Limit(perSec) {
			lim.SetLimit(rate.Limit(perSec))
			lim.SetBurst(burst(perSec))
		}
		return
	}
	t.limiters[campaignID] = rate.NewLimiter(rate.Limit(perSec), burst(perSec))
}

// limiter returns the campaign's limiter, nil without a throttle. fallback is
// the caller's rate, used when Set has not named one.
func (t *Throttle) limiter(campaignID string, fallback int) *rate.Limiter {
	t.mu.Lock()
	defer t.mu.Unlock()
	if lim, ok := t.limiters[campaignID]; ok {
		return lim
	}
	if fallback <= 0 {
		return nil
	}
	lim := rate.NewLimiter(rate.Limit(fallback), burst(fallback))
	t.limiters[campaignID] = lim
	return lim
}

// Wait blocks until the campaign may send one more SMS. fallback is the
// campaign's rate as the caller knows it (<= 0: none).
func (t *Throttle) Wait(ctx context.Context, campaignID string, fallback int) error {
	lim := t.limiter(campaignID, fallback)
	if lim == nil {
		return nil
	}
	r := lim.Reserve()
	d := r.Delay()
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
		r.Cancel()
		return ctx.Err()
	}
}

// Reserve takes the campaign's next slot and returns how long to wait for it.
// The card counts as queued until then.
func (t *Throttle) Reserve(campaignID string, fallback int) time.Duration {
	lim := t.limiter(campaignID, fallback)
	if lim == nil {
		return 0
	}
	d := lim.Reserve().Delay()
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
