package scp81

import (
	"context"
	"maps"
	"slices"
	"time"

	"ota-platform/internal/pipeline"
)

// Places: an engine has MaxSessions places for cards that were sent a trigger
// or have a session open. A card that finds none waits, its trigger unsent, and
// its activation comes again when there is one. The planner sends no more cards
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
	if !m.holds(ev.CardID) && (m.used(time.Now()) >= m.cfg.MaxSessions || !called && len(m.line) > 0) {
		// It is later than its slot in the campaign's rate by then: Held gets
		// it a new one.
		ev.Taken, ev.Held = nil, true
		switch i := slices.IndexFunc(m.line, func(w pipeline.CardEvent) bool { return w.CardID == ev.CardID }); {
		case i >= 0: // it is raised again while it waits (the sweeper)
			m.leaveLine(m.line[i])
			m.line[i] = ev
		case called:
			m.line = slices.Insert(m.line, 0, ev)
		default:
			m.line = append(m.line, ev)
		}
		m.inLine[ev.CampaignID]++
		return nil, false
	}
	m.admitted[ev.CardID] = struct{}{}
	return func() {
		m.mu.Lock()
		delete(m.admitted, ev.CardID)
		m.mu.Unlock()
	}, true
}

// holds: the card has a place. used: how many are taken. Called with mu held.
func (m *Manager) holds(cardID string) bool {
	return m.pending[cardID] != nil || m.sessions[cardID] != nil
}

func (m *Manager) used(now time.Time) int {
	n := len(m.pending) + len(m.sessions) + len(m.admitted)
	for id, c := range m.called {
		switch age := now.Sub(c.at); {
		case age < placeKept:
			n++
		case age > calledKnown:
			delete(m.called, id)
		}
	}
	return n
}

// WaitLine blocks while cards of the campaign wait for a place (the planner).
func (m *Manager) WaitLine(ctx context.Context, campaignID string) error {
	for {
		m.mu.Lock()
		n := m.inLine[campaignID]
		m.mu.Unlock()
		if n == 0 {
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(placeCheck):
		}
	}
}

// leaveLine counts a card out of the line. Called with mu held.
func (m *Manager) leaveLine(ev pipeline.CardEvent) {
	if m.inLine[ev.CampaignID]--; m.inLine[ev.CampaignID] == 0 {
		delete(m.inLine, ev.CampaignID)
	}
}

// SetRunning tells how the manager learns whether a campaign runs: it drops the
// waiting cards of the others, as the executor drops their events. Call it
// before Run.
func (m *Manager) SetRunning(f func(ctx context.Context, campaignID string) bool) { m.running = f }

// dropStopped takes the cards of campaigns that do not run out of the line, and
// those that were called. A resumed campaign plans them again.
func (m *Manager) dropStopped(ctx context.Context) {
	m.mu.Lock()
	stopped := map[string]bool{}
	for id := range m.inLine {
		stopped[id] = false
	}
	for _, c := range m.called {
		stopped[c.campaignID] = false
	}
	m.mu.Unlock()
	any := false
	for id := range stopped {
		stopped[id] = !m.running(ctx, id)
		any = any || stopped[id]
	}
	if !any {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.line = slices.DeleteFunc(m.line, func(ev pipeline.CardEvent) bool { return stopped[ev.CampaignID] })
	maps.DeleteFunc(m.called, func(_ string, c calledCard) bool { return stopped[c.campaignID] })
	for id, s := range stopped {
		if s {
			delete(m.inLine, id)
		}
	}
}

// KeepCampaigns drops the triggers of campaigns that were not among the running
// and paused ones read after asOf: nobody waits for the answer of an aborted
// campaign's card. Open sessions end by themselves.
func (m *Manager) KeepCampaigns(live map[string]bool, asOf time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, p := range m.pending {
		if !live[p.campaignID] && p.created.Before(asOf) {
			delete(m.pending, id)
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
		n := 0
		if len(m.line) > 0 {
			n = min(len(m.line), max(0, m.cfg.MaxSessions-m.used(now)))
		}
		called := m.line[:n:n]
		if m.line = m.line[n:]; len(m.line) == 0 {
			m.line = nil
		}
		for _, ev := range called {
			m.called[ev.CardID] = calledCard{campaignID: ev.CampaignID, at: now}
			m.leaveLine(ev)
		}
		m.mu.Unlock()
		for _, ev := range called {
			_ = m.events.Publish(ctx, ev) // the engine's own queue: it takes every event
		}
	}
}
