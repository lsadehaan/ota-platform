package pgstore

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"gorm.io/gorm"
)

// CounterAllocator reserves n counter values for a card/application in the
// database and returns the value just below the reserved range, i.e. the
// reserved values are start+1 .. start+n.
type CounterAllocator func(ctx context.Context, cardID, applicationID string, n int64) (start int64, err error)

// NewDBCounterAllocator allocates counter ranges from the card_counters table.
// The UPDATE is atomic, so ranges never overlap across campaigns, workers or
// engine restarts.
func NewDBCounterAllocator(db *gorm.DB) CounterAllocator {
	return func(ctx context.Context, cardID, applicationID string, n int64) (int64, error) {
		var start int64
		err := db.WithContext(ctx).Raw(
			`INSERT INTO card_counters (card_id, application_id, counter_value)
			 VALUES ($1::uuid, $2::uuid, $3)
			 ON CONFLICT (card_id, application_id)
			 DO UPDATE SET counter_value = card_counters.counter_value + EXCLUDED.counter_value
			 RETURNING counter_value - $3`,
			cardID, applicationID, n,
		).Scan(&start).Error
		if err != nil {
			return 0, fmt.Errorf("allocate counter for card %s app %s: %w", cardID, applicationID, err)
		}
		return start, nil
	}
}

// CounterStore hands out TS 102 225 replay counters (CNTR).
//
// The planner reserves one value per campaign step in card_counters before a
// shard starts (PreloadCounters), so the normal path needs no database access.
// A counter must never be sent twice: once a card has used its reserved range
// (retries, extra steps) the next value is allocated from the database before
// it is handed out. Values are therefore always backed by card_counters and
// survive engine restarts.
type CounterStore struct {
	mu       sync.Mutex
	counters map[string]int64    // "cardID:appID" -> last value handed out
	limits   map[string]int64    // "cardID:appID" -> highest value reserved in the database
	cardApps map[string][]string // cardID -> []appID (for O(1) eviction)
	allocate CounterAllocator
}

// NewCounterStore returns a store that allocates from the database with
// allocate whenever a card has no reserved values left.
func NewCounterStore(allocate CounterAllocator) *CounterStore {
	return &CounterStore{
		counters: make(map[string]int64),
		limits:   make(map[string]int64),
		cardApps: make(map[string][]string),
		allocate: allocate,
	}
}

func counterKey(cardID, applicationID string) string {
	return cardID + ":" + applicationID
}

// IncrCounter returns the next counter value for the card/application.
func (s *CounterStore) IncrCounter(ctx context.Context, cardID, applicationID string) (int64, error) {
	key := counterKey(cardID, applicationID)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.counters[key] >= s.limits[key] {
		start, err := s.allocate(ctx, cardID, applicationID, 1)
		if err != nil {
			return 0, err
		}
		s.track(key, cardID, applicationID)
		if start > s.counters[key] {
			s.counters[key] = start
		}
		s.limits[key] = start + 1
	}
	s.counters[key]++
	return s.counters[key], nil
}

// track adds the key to the eviction index the first time it is seen.
// Caller holds s.mu.
func (s *CounterStore) track(key, cardID, applicationID string) {
	if _, ok := s.limits[key]; !ok {
		s.cardApps[cardID] = append(s.cardApps[cardID], applicationID)
	}
}

// EvictCard removes all counter entries for a card.
// Called when a card reaches terminal state to bound memory growth.
func (s *CounterStore) EvictCard(cardID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, appID := range s.cardApps[cardID] {
		key := counterKey(cardID, appID)
		delete(s.counters, key)
		delete(s.limits, key)
	}
	delete(s.cardApps, cardID)
}

// PreloadCounters records ranges reserved by the planner: for each
// "cardID:appID" key, values start+1 .. start+reserved are reserved in
// card_counters.
func (s *CounterStore) PreloadCounters(starts map[string]int64, reserved int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, start := range starts {
		idx := strings.IndexByte(k, ':')
		if idx < 0 {
			continue
		}
		s.track(k, k[:idx], k[idx+1:])
		// Ranges come from an atomic UPDATE and only move up; never move a
		// card's counter backwards (another campaign may be using it).
		if start > s.counters[k] {
			s.counters[k] = start
		}
		if start+reserved > s.limits[k] {
			s.limits[k] = start + reserved
		}
	}
}
