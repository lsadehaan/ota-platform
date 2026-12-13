package pipeline

import (
	"context"
	"testing"
	"time"
)

// A rate from Set wins over the caller's, also when it removes the throttle.
func TestThrottleSet(t *testing.T) {
	th := NewThrottle()
	th.Set("c", 0)
	for range 5 {
		if d := th.Reserve("c", 10); d != 0 {
			t.Fatalf("throttle removed by Set: delay %v", d)
		}
	}
	th.Set("c", 10)
	var last time.Duration
	for range 5 {
		last = th.Reserve("c", 1000)
	}
	if last < 350*time.Millisecond || last > 450*time.Millisecond {
		t.Fatalf("fifth slot at 10/s in %v, want about 400ms", last)
	}
	// A higher rate takes effect for the next slots.
	th.Set("c", 1000)
	time.Sleep(450 * time.Millisecond)
	if d := th.Reserve("c", 10); d > 10*time.Millisecond {
		t.Fatalf("after raising the rate: delay %v", d)
	}
}

// Cards held back by the throttle count as queued until their slot.
func TestThrottleQueued(t *testing.T) {
	th := NewThrottle()
	th.Set("c", 10)
	for range 4 {
		th.Reserve("c", 0)
	}
	if q := th.Queued(); q != 3 {
		t.Fatalf("queued after 4 reservations at burst 1: %d, want 3", q)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- th.Wait(ctx, "c", 0) }()
	time.Sleep(20 * time.Millisecond)
	if q := th.Queued(); q != 4 {
		t.Fatalf("queued with a waiting planner: %d, want 4", q)
	}
	cancel()
	if err := <-done; err == nil {
		t.Fatal("Wait returned without the context error")
	}
	time.Sleep(400 * time.Millisecond)
	if q := th.Queued(); q != 0 {
		t.Fatalf("queued once all slots passed: %d", q)
	}
}

// The link gate holds waiters while off and lets them through when on.
func TestLinkGate(t *testing.T) {
	g := NewLinkGate()
	if err := g.Wait(context.Background()); err != nil || g.Off() {
		t.Fatal("a new gate is open")
	}
	g.Set(true)
	done := make(chan error, 1)
	go func() { done <- g.Wait(context.Background()) }()
	select {
	case <-done:
		t.Fatal("Wait returned while sending is off")
	case <-time.After(50 * time.Millisecond):
	}
	g.Set(false)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("Wait did not return once sending is on")
	}
	g.Set(true)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := g.Wait(ctx); err == nil {
		t.Fatal("Wait ignored the context")
	}
	var nilGate *LinkGate
	if nilGate.Off() || nilGate.Wait(context.Background()) != nil {
		t.Fatal("a nil gate is open")
	}
}
