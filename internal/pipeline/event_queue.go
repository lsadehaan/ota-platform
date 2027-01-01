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
// without a goroutine per card. The activate workers take with Due what is
// due before they take a new card from the planner, and wait at C().
//
// The queue is bounded by the cards in flight: each card has at most a few
// events of its own waiting here.
type EventQueue struct {
	mu   sync.Mutex
	h    eventHeap
	seq  uint64
	wake chan struct{}
	out  chan CardEvent
}

// NewEventQueue creates an empty queue. Run must be running for C() to
// deliver.
func NewEventQueue() *EventQueue {
	return &EventQueue{wake: make(chan struct{}, 1), out: make(chan CardEvent)}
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

// C delivers the events that are due, earliest first.
func (q *EventQueue) C() <-chan CardEvent { return q.out }

// Due returns an event that is due, if there is one. C alone is no priority: it
// has nothing for a moment after each event, and a worker would take a new card
// instead. Cards would then start much faster than they end.
func (q *EventQueue) Due() (CardEvent, bool) {
	ev, _, due := q.next(time.Now())
	return ev, due
}

// Len is the number of queued events, due or not.
func (q *EventQueue) Len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.h.Len()
}

// Run delivers due events on C() until ctx ends.
func (q *EventQueue) Run(ctx context.Context) {
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for {
		ev, wait, due := q.next(time.Now())
		if due {
			select {
			case q.out <- ev:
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

// next pops the first event if it is due; otherwise it returns how long until
// it is (0 when the queue is empty).
func (q *EventQueue) next(now time.Time) (CardEvent, time.Duration, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.h.Len() == 0 {
		return CardEvent{}, 0, false
	}
	if wait := q.h[0].at.Sub(now); wait > 0 {
		return CardEvent{}, wait, false
	}
	return heap.Pop(&q.h).(queuedEvent).ev, 0, true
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
