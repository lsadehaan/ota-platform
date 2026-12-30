package planner

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"ota-platform/internal/db"
	"ota-platform/internal/pipeline"
)

// ShardPreloader batch-loads card data from Postgres and populates
// process-local caches before shard events are published. If nil, the
// executor looks the cards up one by one.
type ShardPreloader interface {
	PreloadShard(ctx context.Context, campaignID string, cardIDs []string) error
}

// Publisher hands a card event to the executor. It blocks while the
// executor's activate channel is full: that is the planner's backpressure.
type Publisher interface {
	Publish(ctx context.Context, message interface{}) error
}

// Service feeds the cards of running campaigns to the executor. Each running
// campaign with pending shards gets one dispatcher, which claims the
// campaign's shards one at a time and publishes their cards, paced by the
// campaign's throttle. A dispatcher holds at most one shard, so the planner
// never reads more cards than it can hand on, and a big or slow campaign does
// not hold up the others.
type Service struct {
	db           *gorm.DB
	publisher    Publisher
	preloader    ShardPreloader
	throttle     *pipeline.Throttle
	link         *pipeline.LinkGate    // nil: sending is always on
	windows      *pipeline.SendWindows // nil: campaigns send at any time
	logger       *zap.Logger
	pollInterval time.Duration

	mu     sync.Mutex
	active map[uuid.UUID]bool // campaigns with a running dispatcher
	wg     sync.WaitGroup

	shardsClaimed   metric.Int64Counter
	shardsPublished metric.Int64Counter
	preloadFailures metric.Int64Counter
}

func NewService(database *gorm.DB, publisher Publisher, preloader ShardPreloader, throttle *pipeline.Throttle, pollInterval time.Duration, logger *zap.Logger) *Service {
	meter := otel.Meter("campaign-planner")
	shardsClaimed, err := meter.Int64Counter("ota.planner.shards_claimed", metric.WithDescription("Planner shards claimed"))
	if err != nil {
		logger.Warn("create planner shards_claimed metric", zap.Error(err))
	}
	shardsPublished, err := meter.Int64Counter("ota.planner.shards_published", metric.WithDescription("Planner shards published"))
	if err != nil {
		logger.Warn("create planner shards_published metric", zap.Error(err))
	}
	preloadFailures, err := meter.Int64Counter("ota.planner.preload_failures",
		metric.WithDescription("Shards whose card keys or counters could not be loaded in one go (their cards are looked up one by one)"))
	if err != nil {
		logger.Warn("create planner preload_failures metric", zap.Error(err))
	}
	return &Service{
		db:              database,
		publisher:       publisher,
		preloader:       preloader,
		throttle:        throttle,
		logger:          logger,
		pollInterval:    pollInterval,
		active:          make(map[uuid.UUID]bool),
		shardsClaimed:   shardsClaimed,
		shardsPublished: shardsPublished,
		preloadFailures: preloadFailures,
	}
}

// SetLinkGate makes the planner hold new cards while sending on the SMSC
// link is off.
func (s *Service) SetLinkGate(g *pipeline.LinkGate) { s.link = g }

// SetSendWindows makes the planner hold a campaign's cards outside its send
// window. The planner names a campaign's window when it starts dispatching it.
func (s *Service) SetSendWindows(w *pipeline.SendWindows) { s.windows = w }

// Run starts dispatchers for running campaigns with pending shards until ctx
// ends, then waits for them to stop.
func (s *Service) Run(ctx context.Context) {
	ticker := time.NewTicker(s.pollInterval)
	defer ticker.Stop()
	for {
		s.startDispatchers(ctx)
		select {
		case <-ctx.Done():
			s.wg.Wait()
			return
		case <-ticker.C:
		}
	}
}

type runnableCampaign struct {
	ID         uuid.UUID       `gorm:"column:id"`
	Throttle   *int            `gorm:"column:throttle_sms_per_sec"`
	SendWindow json.RawMessage `gorm:"column:send_window"`
}

func (s *Service) startDispatchers(ctx context.Context) {
	var campaigns []runnableCampaign
	if err := s.db.WithContext(ctx).Raw(`
		SELECT c.id, c.throttle_sms_per_sec, c.send_window FROM campaigns c
		WHERE c.status = 'running'
		  AND EXISTS (SELECT 1 FROM campaign_shards s WHERE s.campaign_id = c.id AND s.status = 'pending')`).
		Scan(&campaigns).Error; err != nil {
		if ctx.Err() == nil {
			s.logger.Error("list campaigns with pending shards", zap.Error(err))
		}
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range campaigns {
		if s.active[c.ID] {
			continue
		}
		perSec := 0
		if c.Throttle != nil {
			perSec = *c.Throttle
		}
		win, err := pipeline.ParseSendWindow(c.SendWindow)
		if err != nil {
			s.logger.Warn("campaign send window unreadable, sending at any time", zap.String("campaign_id", c.ID.String()), zap.Error(err))
		}
		s.windows.Set(c.ID.String(), win)
		s.active[c.ID] = true
		s.wg.Add(1)
		go s.dispatch(ctx, c.ID, perSec)
	}
}

// dispatch publishes the campaign's pending shards in order until none is
// left, the campaign stops running, or ctx ends.
func (s *Service) dispatch(ctx context.Context, campaignID uuid.UUID, perSec int) {
	defer s.wg.Done()
	defer func() {
		s.mu.Lock()
		delete(s.active, campaignID)
		s.mu.Unlock()
	}()
	for ctx.Err() == nil {
		shard, err := s.claimShard(ctx, campaignID)
		if err != nil {
			if ctx.Err() == nil {
				s.logger.Error("claim campaign shard", zap.String("campaign_id", campaignID.String()), zap.Error(err))
			}
			return
		}
		if shard == nil {
			return
		}
		if s.shardsClaimed != nil {
			s.shardsClaimed.Add(ctx, 1)
		}
		if !s.publishShard(ctx, shard, perSec) {
			return
		}
	}
}

// claimShard takes the campaign's next pending shard while the campaign runs,
// or returns nil.
func (s *Service) claimShard(ctx context.Context, campaignID uuid.UUID) (*db.CampaignShard, error) {
	var shards []db.CampaignShard
	err := s.db.WithContext(ctx).Raw(`
		UPDATE campaign_shards
		SET status = 'publishing', claimed_at = now(), updated_at = now()
		WHERE id = (
			SELECT s.id FROM campaign_shards s
			JOIN campaigns c ON c.id = s.campaign_id
			WHERE s.campaign_id = ? AND s.status = 'pending' AND s.claimed_at IS NULL
			  AND c.status = 'running'
			ORDER BY s.sequence
			LIMIT 1
			FOR UPDATE OF s SKIP LOCKED
		)
		RETURNING *`, campaignID).Scan(&shards).Error
	if err != nil || len(shards) == 0 {
		return nil, err
	}
	return &shards[0], nil
}

// publishShard hands the shard's cards to the executor, perSec at most per
// second when the campaign is throttled, and marks the shard. It returns
// false when the dispatcher should stop.
func (s *Service) publishShard(ctx context.Context, shard *db.CampaignShard, perSec int) bool {
	log := s.logger.With(zap.String("shard_id", shard.ID.String()), zap.String("campaign_id", shard.CampaignID.String()))
	var events []pipeline.CardEvent
	if err := json.Unmarshal(shard.Items, &events); err != nil {
		// A shard that cannot be read would fail the same way again: set it
		// aside. Its cards stay pending, and recovery plans them at the next
		// start.
		log.Error("unreadable shard items, shard skipped", zap.Error(err))
		s.markShard(shard.ID, "published")
		return true
	}

	// Batch-preload card keys and counters into process-local caches. A shard
	// whose preload fails is still published: one unreadable key fails the
	// whole batch, and looked up one by one only that card fails, with its
	// reason. It is slower, so it is an error in the log and in
	// ota.planner.preload_failures.
	if s.preloader != nil && len(events) > 0 {
		cardIDs := make([]string, 0, len(events))
		for _, ev := range events {
			cardIDs = append(cardIDs, ev.CardID)
		}
		if err := s.preloader.PreloadShard(ctx, shard.CampaignID.String(), cardIDs); err != nil {
			log.Error("shard preload failed, its cards are looked up one by one", zap.Int("cards", len(cardIDs)), zap.Error(err))
			if s.preloadFailures != nil {
				s.preloadFailures.Add(ctx, 1)
			}
		}
	}

	campaignID := shard.CampaignID.String()
	for i, event := range events {
		err := s.link.Wait(ctx)
		if err == nil {
			err = s.windows.Wait(ctx, campaignID)
		}
		if err == nil {
			err = s.throttle.Wait(ctx, campaignID, perSec)
		}
		if err == nil {
			err = s.publisher.Publish(ctx, event)
		}
		if err == nil {
			continue
		}
		// Only shutdown stops a publish. A shard none of whose cards went
		// out is claimed again; a partly published one is rebuilt from the
		// card states by recovery at the next start.
		if i == 0 {
			s.markShard(shard.ID, "pending")
		} else {
			log.Warn("leaving partially published shard for recovery at the next start",
				zap.Int("published_events", i), zap.Int("shard_size", len(events)), zap.Error(err))
		}
		return false
	}
	s.markShard(shard.ID, "published")
	if s.shardsPublished != nil {
		s.shardsPublished.Add(ctx, 1)
	}
	return true
}

// markShard sets the shard's status; it runs also during shutdown.
func (s *Service) markShard(id uuid.UUID, status string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	now := time.Now()
	updates := map[string]interface{}{"status": status, "updated_at": now}
	switch status {
	case "published":
		updates["published_at"] = now
	case "pending":
		updates["claimed_at"] = nil
	}
	if err := s.db.WithContext(ctx).Model(&db.CampaignShard{}).Where("id = ?", id).Updates(updates).Error; err != nil {
		s.logger.Error("update campaign shard", zap.String("shard_id", id.String()), zap.String("status", status), zap.Error(err))
	}
}
