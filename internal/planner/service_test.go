package planner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"gorm.io/gorm"

	"ota-platform/internal/pipeline"
	"ota-platform/internal/testdb"
)

func TestMain(m *testing.M) { os.Exit(testdb.Main(m)) }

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
func (p *recordingPublisher) count(campaignID uuid.UUID) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, ev := range p.events {
		if ev.CampaignID == campaignID.String() {
			n++
		}
	}
	return n
}

// campaign creates a campaign with shards of cardsPerShard cards each.
func campaign(t *testing.T, database *gorm.DB, status string, throttle *int, shards, cardsPerShard int) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if err := database.Exec(`INSERT INTO campaigns (id, name, status, throttle_sms_per_sec) VALUES (?, 'planner-test', ?, ?)`,
		id, status, throttle).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		database.Exec(`DELETE FROM campaign_shards WHERE campaign_id = ?`, id)
		database.Exec(`DELETE FROM campaigns WHERE id = ?`, id)
	})
	for seq := 1; seq <= shards; seq++ {
		events := make([]pipeline.CardEvent, cardsPerShard)
		for i := range events {
			events[i] = pipeline.CardEvent{Type: "card.activate", EventID: uuid.NewString(), CardID: uuid.NewString(), CampaignID: id.String(), Step: 1}
		}
		items, _ := json.Marshal(events)
		if err := database.Exec(`INSERT INTO campaign_shards (id, campaign_id, sequence, status, item_count, items) VALUES (?, ?, ?, 'pending', ?, ?)`,
			uuid.New(), id, seq, cardsPerShard, items).Error; err != nil {
			t.Fatal(err)
		}
	}
	return id
}

func startPlanner(t *testing.T, database *gorm.DB) (*recordingPublisher, context.CancelFunc) {
	t.Helper()
	pub := &recordingPublisher{}
	svc := NewService(database, pub, nil, pipeline.NewThrottle(), 20*time.Millisecond, zap.NewNop())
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

func shardStatuses(t *testing.T, database *gorm.DB, campaignID uuid.UUID) map[string]int {
	t.Helper()
	var rows []struct {
		Status string
		N      int
	}
	if err := database.Raw(`SELECT status, count(*) AS n FROM campaign_shards WHERE campaign_id = ? GROUP BY status`, campaignID).
		Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	out := map[string]int{}
	for _, r := range rows {
		out[r.Status] = r.N
	}
	return out
}

// A campaign with more shards than the planner may hold at once is published
// in full. Before, more than 500 pending shards stopped the planner for good.
func TestBigCampaignIsPublished(t *testing.T) {
	database := testdb.DB(t)
	const shards = 600
	camp := campaign(t, database, "running", nil, shards, 2)
	pub, _ := startPlanner(t, database)
	if !waitFor(t, 20*time.Second, func() bool { return pub.count(camp) == shards*2 }) {
		t.Fatalf("published %d of %d cards", pub.count(camp), shards*2)
	}
	if !waitFor(t, 2*time.Second, func() bool { return shardStatuses(t, database, camp)["published"] == shards }) {
		t.Fatalf("shard statuses %v", shardStatuses(t, database, camp))
	}
}

// A throttled campaign is published at its rate, and it does not hold up an
// unthrottled one.
func TestThrottledCampaignIsPaced(t *testing.T) {
	database := testdb.DB(t)
	perSec := 20
	slow := campaign(t, database, "running", &perSec, 1, 30)
	fast := campaign(t, database, "running", nil, 5, 100)
	started := time.Now()
	pub, _ := startPlanner(t, database)

	if !waitFor(t, 5*time.Second, func() bool { return pub.count(fast) == 500 }) {
		t.Fatalf("unthrottled campaign: %d of 500 cards", pub.count(fast))
	}
	if n := pub.count(slow); n == 30 {
		t.Fatal("the throttled campaign was not paced")
	}
	if !waitFor(t, 5*time.Second, func() bool { return pub.count(slow) == 30 }) {
		t.Fatalf("throttled campaign: %d of 30 cards", pub.count(slow))
	}
	// 30 cards at 20/s with a burst of 2: at least 1.4 s.
	if took := time.Since(started); took < 1300*time.Millisecond {
		t.Fatalf("30 cards at 20/s took %v", took)
	}
}

// The shards of a paused campaign stay pending; they are published when it
// runs again.
func TestPausedCampaignIsNotPublished(t *testing.T) {
	database := testdb.DB(t)
	camp := campaign(t, database, "paused", nil, 3, 5)
	pub, _ := startPlanner(t, database)
	time.Sleep(300 * time.Millisecond)
	if n := pub.count(camp); n != 0 {
		t.Fatalf("published %d cards of a paused campaign", n)
	}
	if err := database.Exec(`UPDATE campaigns SET status = 'running' WHERE id = ?`, camp).Error; err != nil {
		t.Fatal(err)
	}
	if !waitFor(t, 5*time.Second, func() bool { return pub.count(camp) == 15 }) {
		t.Fatalf("published %d of 15 cards after resume", pub.count(camp))
	}
}

// At shutdown a dispatcher blocked on a full executor channel stops, and the
// shard none of whose cards went out is claimed again later.
func TestShutdownReturnsUnpublishedShard(t *testing.T) {
	database := testdb.DB(t)
	camp := campaign(t, database, "running", nil, 1, 3)
	blocked := blockingPublisher{}
	svc := NewService(database, blocked, nil, pipeline.NewThrottle(), 20*time.Millisecond, zap.NewNop())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		svc.Run(ctx)
		close(done)
	}()
	if !waitFor(t, 5*time.Second, func() bool { return shardStatuses(t, database, camp)["publishing"] == 1 }) {
		t.Fatalf("shard not claimed: %v", shardStatuses(t, database, camp))
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("planner did not stop")
	}
	if st := shardStatuses(t, database, camp); st["pending"] != 1 {
		t.Fatalf("shard statuses after shutdown %v, want it pending", st)
	}
}

type blockingPublisher struct{}

func (blockingPublisher) Publish(ctx context.Context, _ interface{}) error {
	<-ctx.Done()
	return ctx.Err()
}

type failingPreloader struct{}

func (failingPreloader) PreloadShard(context.Context, string, []string) error {
	return errors.New("one unreadable key")
}

// A failed preload is an error in the log, and the shard's cards still go out.
func TestFailedPreloadIsReportedAndPublished(t *testing.T) {
	database := testdb.DB(t)
	camp := campaign(t, database, "running", nil, 1, 3)
	core, logs := observer.New(zap.ErrorLevel)
	pub := &recordingPublisher{}
	svc := NewService(database, pub, failingPreloader{}, pipeline.NewThrottle(), 20*time.Millisecond, zap.New(core))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		svc.Run(ctx)
		close(done)
	}()
	published := waitFor(t, 5*time.Second, func() bool { return pub.count(camp) == 3 })
	cancel()
	<-done
	if !published {
		t.Fatalf("published %d of 3 cards", pub.count(camp))
	}
	if logs.FilterMessageSnippet("shard preload failed").Len() != 1 {
		t.Fatalf("errors logged: %v", logs.All())
	}
}
