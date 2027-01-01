package pipeline

import (
	"context"
	"testing"
	"time"
)

func take(t *testing.T, q *EventQueue, within time.Duration) CardEvent {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	ev, ok := q.Take(ctx, nil)
	if !ok {
		t.Fatal("no event delivered")
	}
	return ev
}

// Events come out by due time, and in push order when due together; one due
// later waits for its time.
func TestEventQueueOrder(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	q := NewEventQueue()
	go q.Run(ctx)

	now := time.Now()
	q.Push(CardEvent{EventID: "later"}, now.Add(150*time.Millisecond))
	q.Push(CardEvent{EventID: "a"}, now)
	q.Push(CardEvent{EventID: "b"}, now)
	q.Push(CardEvent{EventID: "earlier"}, now.Add(-time.Second))

	for _, want := range []string{"earlier", "a", "b"} {
		if got := take(t, q, time.Second).EventID; got != want {
			t.Fatalf("got %s, want %s", got, want)
		}
	}
	soon, stop := context.WithTimeout(ctx, 50*time.Millisecond)
	defer stop()
	if ev, ok := q.Take(soon, nil); ok {
		t.Fatalf("%s delivered before it was due", ev.EventID)
	}
	ch := make(chan CardEvent, 1)
	ch <- CardEvent{EventID: "new card"}
	if ev, ok := q.Take(ctx, ch); !ok || ev.EventID != "new card" {
		t.Fatalf("got %+v, want the new card while nothing is due", ev)
	}
	if got := take(t, q, time.Second).EventID; got != "later" {
		t.Fatalf("got %s, want later", got)
	}
	if time.Since(now) < 150*time.Millisecond {
		t.Fatal("delayed event came early")
	}
}

// Push never blocks, also when nobody takes events: a receipt worker that
// queues a resend must not wait for the activate workers.
func TestEventQueuePushNeverBlocks(t *testing.T) {
	q := NewEventQueue() // Run is not running
	done := make(chan struct{})
	go func() {
		for range 100000 {
			q.Push(CardEvent{}, time.Now())
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Push blocked")
	}
	if q.Len() != 100000 {
		t.Fatalf("Len %d", q.Len())
	}
}

// A throttle reservation spaces the campaign's slots at its rate.
func TestThrottleReserve(t *testing.T) {
	th := NewThrottle()
	if d := th.Reserve("c", 1, 0); d != 0 {
		t.Fatalf("no throttle: delay %v", d)
	}
	var last time.Duration
	for range 5 {
		last = th.Reserve("c", 1, 10)
	}
	// Burst 1 at 10/s: the fifth slot is about 0.4 s out.
	if last < 350*time.Millisecond || last > 450*time.Millisecond {
		t.Fatalf("fifth slot in %v, want about 400ms", last)
	}
}
