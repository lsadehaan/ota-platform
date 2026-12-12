package pipeline

import (
	"context"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// Throttle paces the SMS of campaigns that set throttle_sms_per_sec. The
// planner waits for a slot before it hands a card to the executor; the
// executor reserves one for each activation it raises itself (resend, next
// step, a queued card's turn) and delays that activation until its slot. Both
// draw from the same budget per campaign, so a card is slowed down, never
// failed, and the campaign as a whole stays at its rate.
type Throttle struct {
	mu       sync.Mutex
	limiters map[string]*rate.Limiter
}

// NewThrottle creates an empty Throttle.
func NewThrottle() *Throttle {
	return &Throttle{limiters: make(map[string]*rate.Limiter)}
}

func (t *Throttle) limiter(campaignID string, perSec int) *rate.Limiter {
	t.mu.Lock()
	defer t.mu.Unlock()
	lim, ok := t.limiters[campaignID]
	if !ok || lim.Limit() != rate.Limit(perSec) {
		// A burst of a tenth of a second keeps the SMS evenly spread.
		lim = rate.NewLimiter(rate.Limit(perSec), max(1, perSec/10))
		t.limiters[campaignID] = lim
	}
	return lim
}

// Wait blocks until the campaign may send one more SMS. perSec <= 0 means
// no throttle.
func (t *Throttle) Wait(ctx context.Context, campaignID string, perSec int) error {
	if perSec <= 0 {
		return nil
	}
	return t.limiter(campaignID, perSec).Wait(ctx)
}

// Reserve takes the campaign's next slot and returns how long to wait for it.
func (t *Throttle) Reserve(campaignID string, perSec int) time.Duration {
	if perSec <= 0 {
		return 0
	}
	return t.limiter(campaignID, perSec).Reserve().Delay()
}

// Forget drops the campaign's limiter (the campaign ended).
func (t *Throttle) Forget(campaignID string) {
	t.mu.Lock()
	delete(t.limiters, campaignID)
	t.mu.Unlock()
}
