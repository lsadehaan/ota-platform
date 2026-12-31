package planner

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"ota-platform/internal/pipeline"
)

type recordingPublisher struct {
	mu     sync.Mutex
	events []pipeline.CardEvent
	at     []time.Time
}

func (p *recordingPublisher) Publish(_ context.Context, message interface{}) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = append(p.events, message.(pipeline.CardEvent))
	p.at = append(p.at, time.Now())
	return nil
}

// count is the number of events of the campaign published so far.
func (p *recordingPublisher) count(campaignID string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, ev := range p.events {
		if ev.CampaignID == campaignID {
			n++
		}
	}
	return n
}

// work is the engine's memory with campaigns of n cards each.
type work struct {
	mu    sync.Mutex
	camps []*campaign
}

type campaign struct {
	id       string
	throttle int
	paused   bool
	cards    int
}

func (w *work) add(cards, throttle int) *campaign {
	c := &campaign{id: uuid.NewString(), cards: cards, throttle: throttle}
	w.camps = append(w.camps, c)
	return c
}

func (w *work) Runnable() []pipeline.RunnableCampaign {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []pipeline.RunnableCampaign
	for _, c := range w.camps {
		if !c.paused && c.cards > 0 {
			out = append(out, pipeline.RunnableCampaign{ID: c.id, Throttle: c.throttle})
		}
	}
	return out
}

func (w *work) Mine(string) bool { return true }
func (w *work) EnterAll(cards []pipeline.CardEvent) ([]pipeline.CardEvent, func()) {
	return cards, func() {}
}

func (w *work) TakeCards(id string, n int) []pipeline.CardEvent {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []pipeline.CardEvent
	for _, c := range w.camps {
		if c.id == id && !c.paused {
			for ; len(out) < n && c.cards > 0; c.cards-- {
				out = append(out, pipeline.CardEvent{Type: "card.activate", EventID: uuid.NewString(), CardID: uuid.NewString(), CampaignID: id, Step: 1})
			}
		}
	}
	return out
}

func startPlanner(t *testing.T, w *work) (*recordingPublisher, context.CancelFunc) {
	t.Helper()
	pub := &recordingPublisher{}
	svc := NewService(w, pub, nil, pipeline.NewThrottle(), 20*time.Millisecond, zap.NewNop())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		svc.Run(ctx)
		close(done)
	}()
	stop := func() {
		cancel()
		<-done
	}
	t.Cleanup(stop)
	return pub, stop
}

func waitFor(t *testing.T, d time.Duration, cond func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return cond()
}

// A campaign of more than one batch is published in full.
func TestBigCampaignIsPublished(t *testing.T) {
	w := &work{}
	camp := w.add(batchSize*3+7, 0)
	pub, _ := startPlanner(t, w)
	if !waitFor(t, 5*time.Second, func() bool { return pub.count(camp.id) == batchSize*3+7 }) {
		t.Fatalf("published %d cards", pub.count(camp.id))
	}
}

// A throttled campaign is published at its rate, and it does not hold up an
// unthrottled one.
func TestThrottledCampaignIsPaced(t *testing.T) {
	w := &work{}
	slow, fast := w.add(30, 20), w.add(500, 0)
	started := time.Now()
	pub, _ := startPlanner(t, w)

	if !waitFor(t, 5*time.Second, func() bool { return pub.count(fast.id) == 500 }) {
		t.Fatalf("unthrottled campaign: %d of 500 cards", pub.count(fast.id))
	}
	if n := pub.count(slow.id); n == 30 {
		t.Fatal("the throttled campaign was not paced")
	}
	if !waitFor(t, 5*time.Second, func() bool { return pub.count(slow.id) == 30 }) {
		t.Fatalf("throttled campaign: %d of 30 cards", pub.count(slow.id))
	}
	// 30 cards at 20/s with a burst of 2: at least 1.4 s.
	if took := time.Since(started); took < 1300*time.Millisecond {
		t.Fatalf("30 cards at 20/s took %v", took)
	}
}

// A paused campaign is published when it runs again.
func TestPausedCampaignIsNotPublished(t *testing.T) {
	w := &work{}
	camp := w.add(15, 0)
	camp.paused = true
	pub, _ := startPlanner(t, w)
	time.Sleep(200 * time.Millisecond)
	if n := pub.count(camp.id); n != 0 {
		t.Fatalf("published %d cards of a paused campaign", n)
	}
	w.mu.Lock()
	camp.paused = false
	w.mu.Unlock()
	if !waitFor(t, 5*time.Second, func() bool { return pub.count(camp.id) == 15 }) {
		t.Fatalf("published %d of 15 cards after resume", pub.count(camp.id))
	}
}

// At shutdown a dispatcher blocked on a full executor channel stops.
func TestShutdownWhileBlocked(t *testing.T) {
	w := &work{}
	w.add(3, 0)
	svc := NewService(w, blockingPublisher{}, nil, pipeline.NewThrottle(), 20*time.Millisecond, zap.NewNop())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		svc.Run(ctx)
		close(done)
	}()
	if !waitFor(t, 5*time.Second, func() bool { return len(w.Runnable()) == 0 }) {
		t.Fatal("no cards taken")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("planner did not stop")
	}
}

type blockingPublisher struct{}

func (blockingPublisher) Publish(ctx context.Context, _ interface{}) error {
	<-ctx.Done()
	return ctx.Err()
}

type failingPreloader struct{}

func (failingPreloader) PreloadCards(context.Context, string, []string) error {
	return errors.New("one unreadable key")
}

// A failed preload is an error in the log, and the batch's cards still go out.
func TestFailedPreloadIsReportedAndPublished(t *testing.T) {
	w := &work{}
	camp := w.add(3, 0)
	core, logs := observer.New(zap.ErrorLevel)
	pub := &recordingPublisher{}
	svc := NewService(w, pub, failingPreloader{}, pipeline.NewThrottle(), 20*time.Millisecond, zap.New(core))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		svc.Run(ctx)
		close(done)
	}()
	published := waitFor(t, 5*time.Second, func() bool { return pub.count(camp.id) == 3 })
	cancel()
	<-done
	if !published {
		t.Fatalf("published %d of 3 cards", pub.count(camp.id))
	}
	if logs.FilterMessageSnippet("preload failed").Len() != 1 {
		t.Fatalf("errors logged: %v", logs.All())
	}
}
