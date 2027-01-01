package scp81

import (
	"context"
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

// Admit takes a place for the card of a card.activate event; done gives it
// back unless PrepareTrigger used it. Without a free place the event waits
// here and is published again, and ok is false.
func (m *Manager) Admit(ev pipeline.CardEvent) (done func(), ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.holds(ev.CardID) && m.used() >= m.cfg.MaxSessions {
		// It is later than its slot in the campaign's rate by then: Held gets
		// it a new one.
		ev.Taken, ev.Held = nil, true
		m.line = append(m.line, ev)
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

func (m *Manager) used() int { return len(m.pending) + len(m.sessions) + len(m.admitted) }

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
// first served, until ctx ends. An event whose campaign stopped meanwhile takes
// no place, so the next round goes on with those behind it.
func (m *Manager) callLine(ctx context.Context) {
	t := time.NewTicker(placeCheck)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		m.mu.Lock()
		n := min(len(m.line), max(0, m.cfg.MaxSessions-m.used()))
		called := m.line[:n:n]
		if m.line = m.line[n:]; len(m.line) == 0 {
			m.line = nil
		}
		for _, ev := range called {
			if m.inLine[ev.CampaignID]--; m.inLine[ev.CampaignID] == 0 {
				delete(m.inLine, ev.CampaignID)
			}
		}
		m.mu.Unlock()
		for _, ev := range called {
			_ = m.events.Publish(ctx, ev) // the engine's own queue: it takes every event
		}
	}
}
