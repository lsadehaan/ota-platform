package main

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"ota-platform/internal/pipeline"
)

// The next steps of cards that have begun go before new cards, however many
// workers there are: otherwise all cards begin before the first ones end.
func TestNextStepsBeforeNewCards(t *testing.T) {
	const cards, steps = 2000, 5
	ctx, stop := context.WithCancel(context.Background())
	first := pipeline.NewEventQueue()
	go first.Run(ctx)
	ch := make(chan pipeline.CardEvent, cards)
	for i := range cards {
		ch <- pipeline.CardEvent{CardID: fmt.Sprint(i)}
	}
	var mu sync.Mutex
	var wg, done sync.WaitGroup
	done.Add(cards)
	open, most := 0, 0
	startWorkerPool(ctx, &wg, first, ch, func(_ context.Context, ev *pipeline.CardEvent) error {
		time.Sleep(10 * time.Microsecond)
		mu.Lock()
		defer mu.Unlock()
		if ev.Step == 0 {
			open++
			most = max(most, open)
		}
		if ev.Step == steps {
			open--
			done.Done()
			return nil
		}
		first.Push(pipeline.CardEvent{CardID: ev.CardID, Step: ev.Step + 1}, time.Now())
		return nil
	}, 32, zap.NewNop())
	done.Wait()
	stop()
	wg.Wait()
	if most > 200 {
		t.Fatalf("%d of %d cards were open at a time", most, cards)
	}
}
