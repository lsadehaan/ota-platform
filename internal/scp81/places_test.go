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
	m := NewManager(&Config{MaxSessions: 2, MaxWaiting: 40, AnswerTimeout: time.Minute}, nil, keystore.NewStore(nil, testWrapper(t), nil), nil, rec, testLogger(t))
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
	m.waiting.add(&pending{cardID: "card1", created: time.Now()})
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

	// One place is free: card3 is called and the place is kept for it.
	called := func(n int) []pipeline.CardEvent {
		t.Helper()
		for range 100 {
			if ev := published(); len(ev) >= n {
				time.Sleep(2 * placeCheck)
				break
			}
			time.Sleep(placeCheck)
		}
		ev := published()
		if len(ev) != n || ev[n-1].CardID != fmt.Sprint("card", n+2) || !ev[n-1].Held {
			t.Fatalf("called %+v, want %d cards in order", ev, n)
		}
		return ev
	}
	done[1]()
	called(1)
	if _, ok := m.Admit(act(6)); ok {
		t.Fatal("card6 passed the line")
	}
	d, ok := m.Admit(act(3))
	if !ok {
		t.Fatal("the place was not kept for card3")
	}
	d()
	called(2)
	// card4 comes too late and another card took its place: it is the next.
	m.mu.Lock()
	m.called["card4"] = calledCard{"camp", time.Now().Add(-placeKept)}
	m.waiting.add(&pending{cardID: "card2", created: time.Now()})
	m.mu.Unlock()
	if _, ok := m.Admit(act(4)); ok {
		t.Fatal("card4 got a place too many")
	}
	m.mu.Lock()
	if len(m.line) != 3 || m.line[0].ev.CardID != "card4" {
		t.Fatalf("line %+v", m.line)
	}
	m.cfg.MaxSessions = 10
	m.mu.Unlock()
	if err := m.WaitLine(ctx, "camp"); err != nil {
		t.Fatal(err)
	}
}

// An aborted campaign gives back the places of its cards; one that started
// after the campaigns were read keeps them.
func TestPlacesOfEndedCampaigns(t *testing.T) {
	m := NewManager(&Config{MaxSessions: 3, MaxWaiting: 60, AnswerTimeout: time.Minute}, nil, keystore.NewStore(nil, testWrapper(t), nil), nil, &recorder{}, testLogger(t))
	now := time.Now()
	m.waiting.add(&pending{cardID: "a", campaignID: "aborted", created: now.Add(-time.Second)})
	m.waiting.add(&pending{cardID: "b", campaignID: "running", created: now.Add(-time.Second)})
	m.waiting.add(&pending{cardID: "c", campaignID: "new", created: now.Add(time.Second)})
	m.KeepCampaigns(map[string]bool{"running": true}, now)
	if w := m.waiting.byCard; w["a"] != nil || w["b"] == nil || w["c"] == nil {
		t.Fatalf("kept %v", m.waiting.byCard)
	}
	if !m.released.has("a") || m.released.has("b") {
		t.Fatal("the trigger of an aborted campaign can be found again")
	}
}

// A card raised again while it waits is in the line once, and the cards of a
// stopped campaign take no places from the others.
func TestLineOfStoppedCampaign(t *testing.T) {
	rec := &recorder{}
	m := NewManager(&Config{MaxSessions: 1, MaxWaiting: 20, AnswerTimeout: time.Minute}, nil, keystore.NewStore(nil, testWrapper(t), nil), nil, rec, testLogger(t))
	m.SetRunning(func(_ context.Context, id string) bool { return id == "running" })
	m.waiting.add(&pending{cardID: "busy", campaignID: "running", created: time.Now()})
	for i := range 100 {
		for retry := range 2 {
			if _, ok := m.Admit(pipeline.CardEvent{CampaignID: "stopped", CardID: fmt.Sprint(i), RetryCount: retry}); ok {
				t.Fatal("no place was free")
			}
		}
	}
	m.Admit(pipeline.CardEvent{CampaignID: "running", CardID: "moved"})
	m.Admit(pipeline.CardEvent{CampaignID: "running", CardID: "next"})
	m.waiting.add(&pending{cardID: "moved"})
	m.ForgetCards(func(id string) bool { return id == "moved" })
	if m.waiting.byCard["moved"] != nil {
		t.Fatal("the trigger of a card of another engine is kept")
	}
	if len(m.line) != 101 || m.line[0].ev.RetryCount != 1 {
		t.Fatalf("%d cards in the line", len(m.line))
	}
	m.waiting.drop("busy")
	m.called["x"] = calledCard{"stopped", time.Now()}
	time.Sleep(20 * time.Millisecond) // coarse clocks
	m.dropStopped(context.Background())
	if len(m.line) != 1 || len(m.called) != 0 {
		t.Fatalf("%d cards in the line, %d called", len(m.line), len(m.called))
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.callLine(ctx)
	if err := m.WaitLine(ctx, "running"); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.called) != 1 || m.called["next"].campaignID != "running" || len(m.line) != 0 {
		t.Fatalf("called %v, line %v", m.called, m.line)
	}
}
