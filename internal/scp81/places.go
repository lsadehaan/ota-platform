package scp81

import (
	"context"
	"maps"
	"slices"
	"time"

	"ota-platform/internal/pipeline"
)

// Places: an engine has MaxSessions places for cards that have a session open or
// are expected to connect now (waiting.go). A card that finds none, or too many
// other cards that were sent a trigger and did not connect, waits, its trigger
// unsent, and its activation comes again when there is a place. The planner sends no more cards
// of a campaign while some of it wait, so the line stays as short as what was
// already on its way.

// placeCheck is how often the line is looked at.
const placeCheck = 50 * time.Millisecond

// A place is kept this long for a card that was called from the line. Its event
// takes that long only behind a low rate, or never comes (its campaign stopped).
const (
	placeKept   = 10 * time.Second
	calledKnown = 10 * time.Minute // it goes to the front of the line if it comes too late
)

// waitingCard is a card in the line.
type waitingCard struct {
	ev    pipeline.CardEvent
	since time.Time
}

// calledCard is a card that was called from the line and has a place kept.
type calledCard struct {
	campaignID string
	at         time.Time
}

// Admit takes a place for the card of a card.activate event; done gives it
// back unless PrepareTrigger used it. Without a free place the event waits
// here and is published again, and ok is false.
func (m *Manager) Admit(ev pipeline.CardEvent) (done func(), ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, called := m.called[ev.CardID]
	delete(m.called, ev.CardID)
	// Nobody passes those in the line.
	if !m.holds(ev.CardID) && (m.free(time.Now()) <= 0 || !called && len(m.line) > 0) {
		// It is later than its slot in the campaign's rate by then: Held gets
		// it a new one.
		ev.Taken, ev.Held = nil, true
		w := waitingCard{ev: ev, since: time.Now()}
		switch i := slices.IndexFunc(m.line, func(w waitingCard) bool { return w.ev.CardID == ev.CardID }); {
		case i >= 0: // it is raised again while it waits (the sweeper)
			m.line[i] = w
		case called:
			m.line = slices.Insert(m.line, 0, w)
		default:
			m.line = append(m.line, w)
		}
		return nil, false
	}
	m.admitted[ev.CardID] = struct{}{}
	return func() {
		m.mu.Lock()
		delete(m.admitted, ev.CardID)
		m.mu.Unlock()
	}, true
}

// holds: the card has a place. free: how many more cards can be sent a trigger.
// Called with mu held.
func (m *Manager) holds(cardID string) bool {
	p := m.waiting.byCard[cardID]
	return p != nil && p.stage == expected || m.sessions[cardID] != nil
}

func (m *Manager) free(now time.Time) int {
	m.waiting.age(now, m.cfg.AnswerTimeout)
	n := m.waiting.count[expected] + len(m.admitted) // cards that will connect
	for id, c := range m.called {
		switch age := now.Sub(c.at); {
		case age < placeKept:
			n++
		case age > calledKnown:
			delete(m.called, id)
		}
	}
	return min(m.cfg.MaxSessions-len(m.sessions), m.cfg.MaxWaiting-m.waiting.count[late]) - n
}

// WaitLine blocks while cards of the campaign wait for a place (the planner).
func (m *Manager) WaitLine(ctx context.Context, campaignID string) error {
	for {
		m.mu.Lock()
		waits := slices.ContainsFunc(m.line, func(w waitingCard) bool { return w.ev.CampaignID == campaignID })
		m.mu.Unlock()
		if !waits {
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(placeCheck):
		}
	}
}

// SetRunning tells how the manager learns whether a campaign runs: it drops the
// waiting cards of the others, as the executor drops their events. Call it
// before Run.
func (m *Manager) SetRunning(f func(ctx context.Context, campaignID string) bool) { m.running = f }

// dropStopped takes the cards of campaigns that do not run out of the line, and
// those that were called. A resumed campaign plans them again; it may have done
// so since its state was read, so what came after that stays.
func (m *Manager) dropStopped(ctx context.Context) {
	asOf := time.Now()
	m.mu.Lock()
	stopped := map[string]bool{}
	for _, w := range m.line {
		stopped[w.ev.CampaignID] = false
	}
	for _, c := range m.called {
		stopped[c.campaignID] = false
	}
	m.mu.Unlock()
	for id := range stopped {
		stopped[id] = !m.running(ctx, id)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.line = slices.DeleteFunc(m.line, func(w waitingCard) bool { return stopped[w.ev.CampaignID] && w.since.Before(asOf) })
	maps.DeleteFunc(m.called, func(_ string, c calledCard) bool { return stopped[c.campaignID] && c.at.Before(asOf) })
}

// ForgetCards takes the cards that gone names out of the line: another engine has
// them now. Cards with a session stay until it ends (Busy).
func (m *Manager) ForgetCards(gone func(cardID string) bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.line = slices.DeleteFunc(m.line, func(w waitingCard) bool { return gone(w.ev.CardID) })
	maps.DeleteFunc(m.called, func(id string, _ calledCard) bool { return gone(id) })
	m.released.forget(gone)
	for id := range m.waiting.byCard {
		if gone(id) {
			m.waiting.drop(id)
		}
	}
}

// KeepCampaigns drops the triggers of campaigns that were not among the running
// and paused ones read after asOf: nobody waits for the answer of an aborted
// campaign's card. Open sessions end by themselves.
func (m *Manager) KeepCampaigns(live map[string]bool, asOf time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, p := range m.waiting.byCard {
		if !live[p.campaignID] && p.created.Before(asOf) {
			m.waiting.drop(id)
			m.released.add(id)
		}
	}
}

// callLine publishes as many waiting events as there are places, first come
// first served, until ctx ends, and keeps the places for them.
func (m *Manager) callLine(ctx context.Context) {
	t := time.NewTicker(placeCheck)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		m.dropStopped(ctx)
		m.mu.Lock()
		now := time.Now()
		m.released.age(now)
		n := 0
		if len(m.line) > 0 {
			n = min(len(m.line), max(0, m.free(now)))
		}
		called := m.line[:n:n]
		if m.line = m.line[n:]; len(m.line) == 0 {
			m.line = nil
		}
		for _, w := range called {
			m.called[w.ev.CardID] = calledCard{campaignID: w.ev.CampaignID, at: now}
		}
		m.mu.Unlock()
		for _, w := range called {
			_ = m.events.Publish(ctx, w.ev) // the engine's own queue: it takes every event
		}
	}
}
