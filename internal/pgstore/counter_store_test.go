package pgstore

import (
	"context"
	"sync"
	"testing"
)

// fakeAllocator mimics card_counters: one monotonic value per key.
type fakeAllocator struct {
	mu    sync.Mutex
	db    map[string]int64
	calls int
}

func (f *fakeAllocator) alloc(_ context.Context, cardID, appID string, n int64) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	k := counterKey(cardID, appID)
	start := f.db[k]
	f.db[k] = start + n
	return start, nil
}

// reserve mimics the planner's batch UPDATE ... RETURNING start_value.
func (f *fakeAllocator) reserve(s *CounterStore, cardID, appID string, n int64) {
	start, _ := f.alloc(context.Background(), cardID, appID, n)
	s.PreloadCounters(map[string]int64{counterKey(cardID, appID): start}, n)
}

func TestCounterStore_NeverReusesAcrossRetriesAndRestarts(t *testing.T) {
	ctx := context.Background()
	f := &fakeAllocator{db: map[string]int64{}}
	seen := map[int64]bool{}
	next := func(s *CounterStore) int64 {
		v, err := s.IncrCounter(ctx, "card", "app")
		if err != nil {
			t.Fatal(err)
		}
		if seen[v] {
			t.Fatalf("counter %d handed out twice", v)
		}
		seen[v] = true
		return v
	}

	s := NewCounterStore(f.alloc)
	f.reserve(s, "card", "app", 1) // campaign with one step
	if v := next(s); v != 1 {
		t.Fatalf("first value %d, want 1", v)
	}
	calls := f.calls
	next(s) // retry: beyond the reservation, must hit the database
	next(s)
	if f.calls != calls+2 {
		t.Fatalf("retries made %d allocations, want 2", f.calls-calls)
	}

	// Engine restart: a fresh store, a new campaign reserves again.
	s = NewCounterStore(f.alloc)
	f.reserve(s, "card", "app", 1)
	if v := next(s); v != 4 {
		t.Fatalf("after restart got %d, want 4", v)
	}
}

func TestCounterStore_ConcurrentCampaignsSameCard(t *testing.T) {
	ctx := context.Background()
	f := &fakeAllocator{db: map[string]int64{}}
	s := NewCounterStore(f.alloc)
	f.reserve(s, "card", "app", 2) // campaign A: 1..2
	a, _ := s.IncrCounter(ctx, "card", "app")
	f.reserve(s, "card", "app", 2) // campaign B: 3..4
	seen := map[int64]bool{a: true}
	for i := 0; i < 4; i++ {
		v, _ := s.IncrCounter(ctx, "card", "app")
		if seen[v] || v > f.db[counterKey("card", "app")] {
			t.Fatalf("value %d reused or not backed by the database (db=%d)", v, f.db[counterKey("card", "app")])
		}
		seen[v] = true
	}
}

func TestCounterStore_Evict(t *testing.T) {
	f := &fakeAllocator{db: map[string]int64{}}
	s := NewCounterStore(f.alloc)
	f.reserve(s, "card", "app", 1)
	s.EvictCard("card")
	if len(s.counters) != 0 || len(s.limits) != 0 || len(s.cardApps) != 0 {
		t.Fatalf("not evicted: %v %v %v", s.counters, s.limits, s.cardApps)
	}
	v, _ := s.IncrCounter(context.Background(), "card", "app")
	if v != 2 {
		t.Fatalf("after eviction got %d, want 2 (allocated from the database)", v)
	}
}
