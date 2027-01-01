package scp81

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"ota-platform/internal/keystore"
	"ota-platform/internal/msgid"
	"ota-platform/internal/pipeline"
)

// Cards that never connect give their place back after the time in which the
// others connect, count for the second limit, and stop counting once their phone
// must be off.
func TestCardsThatNeverConnect(t *testing.T) {
	m := NewManager(&Config{MaxSessions: 10, MaxWaiting: 30, AnswerTimeout: 2 * time.Minute}, nil,
		keystore.NewStore(nil, testWrapper(t), nil), nil, &recorder{}, testLogger(t))
	now := time.Now()
	n := 0
	trigger := func(want int) {
		t.Helper()
		if f := m.free(now); f != want {
			t.Fatalf("%d cards can be sent a trigger, want %d", f, want)
		}
		for range max(0, want) {
			n++
			m.waiting.add(&pending{cardID: fmt.Sprint(n), created: now})
		}
	}
	trigger(10)
	now = now.Add(connectUnknown - time.Second)
	trigger(0) // nothing is known about the time yet
	now = now.Add(time.Second)
	trigger(10)
	now = now.Add(connectUnknown)
	trigger(10) // 20 late ones, 10 more make 30
	now = now.Add(connectUnknown)
	trigger(0) // 30 late ones
	now = now.Add(30 * time.Second)
	trigger(10) // the first ten have been waiting for two minutes
	if c := m.waiting.count; c != [gone]int{10, 20, 10} {
		t.Fatalf("expected, late, overdue: %v", c)
	}

	// A late card that connects has a session, and no new one is called for it.
	p := m.waiting.byCard["11"]
	m.waiting.connected(p, now)
	m.sessions["11"] = &session{}
	trigger(-1)
	// Another trigger for a late card needs a place, one for an expected card has it.
	if m.holds("12") || !m.holds("40") || !m.holds("11") {
		t.Fatal("who has a place")
	}
	if _, ok := m.Admit(pipeline.CardEvent{CardID: "12"}); ok {
		t.Fatal("a late card got a place")
	}
	for id := range m.waiting.byCard {
		m.waiting.drop(id)
	}
	m.waiting.age(now.Add(time.Hour), time.Minute)
	if m.waiting.count != [gone]int{} || m.waiting.queue[expected] != nil || m.waiting.queue[late] != nil {
		t.Fatalf("left: %+v", m.waiting)
	}
}

// The time a place is kept follows the cards that connect. The time a phone was
// off does not count.
func TestConnectTime(t *testing.T) {
	w := newWaiting()
	now := time.Now()
	connect := func(n int, after time.Duration) {
		for range n {
			p := &pending{cardID: "c", created: now.Add(-after)}
			w.add(p)
			w.age(now, 2*time.Minute)
			w.connected(p, now)
		}
	}
	connect(connectEnough-1, 4*time.Second)
	if w.usual != connectUnknown {
		t.Fatalf("%v after too few cards", w.usual)
	}
	connect(100, 4*time.Second)
	if w.usual != 5*time.Second {
		t.Fatalf("%v, want 5s", w.usual)
	}
	connect(connectSamples, 24*time.Hour)
	if w.usual != 5*time.Second {
		t.Fatalf("%v after phones that were off", w.usual)
	}
	connect(connectSamples, 40*time.Second) // the network got slow
	if w.usual != 50*time.Second {
		t.Fatalf("%v, want 50s", w.usual)
	}
	connect(connectSamples, time.Millisecond)
	if w.usual != connectShortest {
		t.Fatalf("%v, want the shortest", w.usual)
	}
}

// A card connects for a trigger this engine does not know, because it restarted
// or took the card over: it gets its session, and only one.
func TestTriggerOfBefore(t *testing.T) {
	e := newEnv(t, twoStepPlan(t))
	msgID := msgid.New()
	var w *Waited
	asked := func() {}
	var here atomic.Bool
	here.Store(true)
	locked := func(f func()) { e.m.mu.Lock(); defer e.m.mu.Unlock(); f() }
	e.m.SetWaited(func(context.Context, string) *Waited { asked(); return w }, func(string) (func(), bool) { return func() {}, here.Load() },
		func(*gorm.DB, string) error { return nil })
	post := func() *reply {
		tk, _ := e.handshake(e.identity(0x40))
		return e.connect(tk).mustPost("/scp81/admin", nil, nil)
	}
	if r := post(); r.status != 204 {
		t.Fatalf("no trigger: %d", r.status)
	}
	w = &Waited{CampaignID: e.campID, MsgID: msgID, Attempt: 1}
	asked = func() { e.m.Release(e.campID, e.cardID) } // the executor gives the trigger up meanwhile
	if r := post(); r.status != 204 {
		t.Fatalf("a trigger that was given up: %d", r.status)
	}
	asked = func() {}
	locked(func() { e.m.released.age(time.Now().Add(time.Minute)) })
	if r := post(); r.status != 204 {
		t.Fatalf("a trigger that was given up before, and that is not stored yet: %d", r.status)
	}
	locked(func() { e.m.released.age(time.Now().Add(2 * time.Minute)) })
	here.Store(false)
	tk, _ := e.handshake(e.identity(0x40))
	if r, err := e.connect(tk).post("/scp81/admin", nil, nil); err == nil {
		t.Fatalf("another engine takes the card over: %d", r.status)
	}
	here.Store(true)
	if r := post(); r.status != 200 {
		t.Fatalf("a trigger of before: %d", r.status)
	}
	e.m.mu.Lock()
	samples := len(e.m.waiting.times)
	e.m.mu.Unlock()
	if samples != 0 {
		t.Fatal("the age of a trigger of before counts as time to connect")
	}
	if ev := e.ev.wait(t, EventSessionStarted); ev.MsgID != msgID || ev.CampaignID != e.campID {
		t.Fatalf("started %+v", ev)
	}
	// Another connection had looked the trigger up when the session began.
	locked(func() { delete(e.m.sessions, e.cardID) })
	if r := post(); r.status != 204 {
		t.Fatalf("the trigger of an ended session: %d", r.status)
	}
	locked(func() { e.m.released.drop(e.cardID) })
	if r := post(); r.status != 204 { // the executor has not noted the end yet
		t.Fatalf("a second session for the same trigger: %d", r.status)
	}
}

// No script goes out before the session is recorded: after a crash, or at another
// engine, the trigger could get another one.
func TestNoScriptWithoutRecord(t *testing.T) {
	for name, c := range map[string]struct {
		msgID string
		fence error
	}{
		"the database refuses it":     {msgID: "not a UUID"},
		"another engine has the card": {msgID: msgid.New(), fence: errors.New("not the owner")},
	} {
		t.Run(name, func(t *testing.T) {
			plan := twoStepPlan(t)
			e := newEnv(t, plan)
			e.m.mu.Lock()
			e.m.fence = func(*gorm.DB, string) error { return c.fence }
			e.m.waiting.add(&pending{campaignID: e.campID, cardID: e.cardID, msgID: c.msgID, plan: plan, created: time.Now()})
			e.m.mu.Unlock()
			tk, _ := e.handshake(e.identity(0x40))
			if r, err := e.connect(tk).post("/scp81/admin", nil, nil); err == nil {
				t.Fatalf("answer %d", r.status)
			}
			if ev := e.ev.wait(t, EventSessionFinished); ev.SessionOK || !ev.Retryable {
				t.Fatalf("finished %+v", ev)
			}
		})
	}
}
