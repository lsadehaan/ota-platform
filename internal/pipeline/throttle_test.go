package pipeline

import (
	"context"
	"sync"
	"sync/atomic"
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
	// Without a link it stays closed when sending is switched on, and the other
	// way round. Off is only the switch.
	g.SetLink(false)
	g.Set(false)
	if !g.Closed() || g.Off() {
		t.Fatal("sending is on, but there is no link")
	}
	g.Set(true)
	g.SetLink(true)
	if !g.Closed() || !g.Off() {
		t.Fatal("the link is there, but sending is off")
	}
	g.Set(false)
	if err := g.Wait(context.Background()); err != nil || g.Closed() {
		t.Fatal("sending is on and the link is there")
	}
	var nilGate *LinkGate
	if nilGate.Off() || nilGate.Closed() || nilGate.Wait(context.Background()) != nil {
		t.Fatal("a nil gate is open")
	}
}

// Engines that share a rate send at it together, also while their parts change.
func TestThrottleParts(t *testing.T) {
	for _, link := range []bool{false, true} {
		const perSec = 200
		parts := []float64{0.5, 0.25, 0.25}
		var engines []*Throttle
		for _, part := range parts {
			th := NewThrottle()
			if link {
				th.SetCap(perSec)
			} else {
				th.Set("c", perSec)
			}
			th.SetPart(part)
			engines = append(engines, th)
		}
		ctx, stop := context.WithTimeout(context.Background(), time.Second)
		var sent atomic.Int64
		var wg sync.WaitGroup
		for _, th := range engines {
			for range 50 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for th.Wait(ctx, "c", 0) == nil {
						sent.Add(1)
					}
				}()
			}
		}
		time.Sleep(500 * time.Millisecond)
		// The first one stops, the others take over its part.
		engines[0].SetPart(0)
		engines[1].SetPart(0.5)
		engines[2].SetPart(0.5)
		wg.Wait()
		stop()
		if n := sent.Load(); n < perSec*7/10 || n > perSec*13/10 {
			t.Errorf("link=%v: %d SMS in a second, want about %d", link, n, perSec)
		}
	}
}
