package pipeline

import (
	"container/heap"
	"context"
	"fmt"
	"sync"
	"time"
)

// EventQueue holds the card events the engine raises itself: resends, next
// steps, response timeouts, queued cards whose turn came and SCP81 session
// events. Push never blocks, so a worker that handles a receipt never waits
// for planner traffic, and an event can be due later (a throttled resend)
// without a goroutine per card. The activate workers take from here before
// they take new cards from the planner (Take).
//
// The queue is bounded by the cards in flight: each card has at most a few
// events of its own waiting here.
type EventQueue struct {
	mu   sync.Mutex
	h    eventHeap
	seq  uint64
	wake chan struct{}
	due  chan struct{} // tells a worker that waits to look
}

// NewEventQueue creates an empty queue. Run must be running for Take to see
// what becomes due.
func NewEventQueue() *EventQueue {
	return &EventQueue{wake: make(chan struct{}, 1), due: make(chan struct{})}
}

// Push queues ev for delivery at at (now or in the past: at once).
func (q *EventQueue) Push(ev CardEvent, at time.Time) {
	q.mu.Lock()
	q.seq++
	heap.Push(&q.h, queuedEvent{ev: ev, at: at, seq: q.seq})
	q.mu.Unlock()
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// Publish queues a CardEvent for delivery now (the SCP81 manager's publisher).
func (q *EventQueue) Publish(_ context.Context, message interface{}) error {
	ev, ok := message.(CardEvent)
	if !ok {
		return fmt.Errorf("EventQueue: expected CardEvent, got %T", message)
	}
	q.Push(ev, time.Now())
	return nil
}

// Take returns the earliest event that is due. If there is none it waits for the
// next one or for a new card from ch (nil: none), whichever comes first. It
// returns false when ctx has ended. q can be nil: there is only ch then.
//
// What is due goes strictly before new cards. Otherwise cards would begin faster
// than they end.
func (q *EventQueue) Take(ctx context.Context, ch <-chan CardEvent) (CardEvent, bool) {
	var due <-chan struct{}
	if q != nil {
		due = q.due
	}
	for ctx.Err() == nil {
		if q != nil {
			if ev, ok := q.next(time.Now()); ok {
				return ev, true
			}
		}
		select {
		case <-due:
		case ev := <-ch:
			return ev, true
		case <-ctx.Done():
		}
	}
	return CardEvent{}, false
}

// Len is the number of queued events, due or not.
func (q *EventQueue) Len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.h.Len()
}

// Run wakes the workers in Take when events are due, until ctx ends. The events
// stay in the queue until a worker takes them, so they keep their order.
func (q *EventQueue) Run(ctx context.Context) {
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for {
		wait, due := q.wait(time.Now())
		if due {
			select {
			case q.due <- struct{}{}:
				continue
			case <-ctx.Done():
				return
			}
		}
		var tick <-chan time.Time
		if wait > 0 {
			timer.Reset(wait)
			tick = timer.C
		}
		select {
		case <-q.wake:
		case <-tick:
		case <-ctx.Done():
			return
		}
	}
}

// wait returns how long until the first event is due (0 when the queue is
// empty), and whether it is now.
func (q *EventQueue) wait(now time.Time) (time.Duration, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.h.Len() == 0 {
		return 0, false
	}
	wait := q.h[0].at.Sub(now)
	return max(wait, 0), wait <= 0
}

// next pops the first event if it is due.
func (q *EventQueue) next(now time.Time) (CardEvent, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.h.Len() == 0 || q.h[0].at.After(now) {
		return CardEvent{}, false
	}
	return heap.Pop(&q.h).(queuedEvent).ev, true
}

type queuedEvent struct {
	ev  CardEvent
	at  time.Time
	seq uint64 // first in, first out among events due at the same time
}

type eventHeap []queuedEvent

func (h eventHeap) Len() int { return len(h) }
func (h eventHeap) Less(i, j int) bool {
	if !h[i].at.Equal(h[j].at) {
		return h[i].at.Before(h[j].at)
	}
	return h[i].seq < h[j].seq
}
func (h eventHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *eventHeap) Push(x any)   { *h = append(*h, x.(queuedEvent)) }
func (h *eventHeap) Pop() any {
	old := *h
	n := len(old)
	it := old[n-1]
	old[n-1] = queuedEvent{}
	*h = old[:n-1]
	return it
}
