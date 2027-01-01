package scp81

import (
	"context"
	"fmt"
	"testing"
	"time"

	"ota-platform/internal/keystore"
	"ota-platform/internal/pipeline"
)

// More cards than places: those without one wait and get their turn in order,
// and the planner of their campaign waits with them.
func TestPlaces(t *testing.T) {
	rec := &recorder{}
	m := NewManager(&Config{MaxSessions: 2}, nil, keystore.NewStore(nil, testWrapper(t), nil), nil, rec, testLogger(t))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.callLine(ctx)
	act := func(n int) pipeline.CardEvent {
		return pipeline.CardEvent{Type: "card.activate", CampaignID: "camp", CardID: fmt.Sprint("card", n), Step: 1}
	}
	published := func() []pipeline.CardEvent {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		return append([]pipeline.CardEvent(nil), rec.events...)
	}

	var done []func()
	for i := 1; i <= 2; i++ {
		d, ok := m.Admit(act(i))
		if !ok {
			t.Fatalf("card %d: no place", i)
		}
		done = append(done, d)
	}
	for i := 3; i <= 5; i++ {
		if _, ok := m.Admit(act(i)); ok {
			t.Fatalf("card %d got a third place", i)
		}
	}
	// A card that has a session keeps its place for another trigger.
	m.mu.Lock()
	m.pending["card1"] = &pending{}
	m.mu.Unlock()
	done[0]()
	if d, ok := m.Admit(act(1)); !ok {
		t.Fatal("a card with a place had to wait")
	} else {
		d()
	}

	short, stop := context.WithTimeout(ctx, 3*placeCheck)
	defer stop()
	if m.WaitLine(short, "camp") == nil {
		t.Fatal("the planner did not wait for the line")
	}
	if err := m.WaitLine(ctx, "other"); err != nil {
		t.Fatalf("another campaign had to wait: %v", err)
	}
	if ev := published(); len(ev) != 0 {
		t.Fatalf("called without a free place: %v", ev)
	}

	done[1]()
	if err := m.WaitLine(ctx, "camp"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * placeCheck)
	ev := published()
	if len(ev) != 3 {
		t.Fatalf("%d cards called, want 3", len(ev))
	}
	for i, e := range ev {
		if e.CardID != fmt.Sprint("card", i+3) || !e.Held {
			t.Fatalf("call %d: %+v", i, e)
		}
	}
}

// An aborted campaign gives back the places of its cards; one that started
// after the campaigns were read keeps them.
func TestPlacesOfEndedCampaigns(t *testing.T) {
	m := NewManager(&Config{MaxSessions: 3}, nil, keystore.NewStore(nil, testWrapper(t), nil), nil, &recorder{}, testLogger(t))
	now := time.Now()
	m.pending["a"] = &pending{campaignID: "aborted", created: now.Add(-time.Second)}
	m.pending["b"] = &pending{campaignID: "running", created: now.Add(-time.Second)}
	m.pending["c"] = &pending{campaignID: "new", created: now.Add(time.Second)}
	m.KeepCampaigns(map[string]bool{"running": true}, now)
	if m.pending["a"] != nil || m.pending["b"] == nil || m.pending["c"] == nil {
		t.Fatalf("kept %v", m.pending)
	}
}
