package executor

import (
	"context"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"time"

	"ota-platform/internal/keystore"
	"ota-platform/internal/pipeline"
	redispkg "ota-platform/internal/redis"
)

// CoordinationStore captures the coordination operations the executor depends on.
type CoordinationStore interface {
	CheckAndSetDedupe(ctx context.Context, eventID string) (bool, error)
	GetCampaignStatus(ctx context.Context, campaignID string) (string, error)
	SetCampaignStatus(ctx context.Context, campaignID, status string) error
	AcquireThrottle(ctx context.Context, campaignID string, ratePerSec int) (bool, error)
	// Card state is per (campaign, card).
	SetCardState(ctx context.Context, campaignID, cardID string, state *redispkg.CardState) error
	GetCardState(ctx context.Context, campaignID, cardID string) (*redispkg.CardState, error)
	GetCachedProfile(ctx context.Context, profileID string, out interface{}) error
	CacheProfile(ctx context.Context, profileID string, profile interface{}) error
	GetCachedCampaignParams(ctx context.Context, campaignID string) (*redispkg.CampaignParams, error)
	CacheCampaignParams(ctx context.Context, campaignID string, params *redispkg.CampaignParams) error
	GetCampaignCommands(ctx context.Context, campaignID string) ([]redispkg.CampaignCommandCache, error)
	CacheCampaignCommands(ctx context.Context, campaignID string, cmds []redispkg.CampaignCommandCache) error
	EvictCardState(campaignID, cardID string)
}

// CounterStore abstracts counter operations (process-local cache, zero DB I/O).
type CounterStore interface {
	IncrCounter(ctx context.Context, cardID, applicationID string) (int64, error)
	EvictCard(cardID string)
}

// WSEvent is the websocket payload type shared with the control plane.
type WSEvent struct {
	Type       string      `json:"type"`
	CampaignID string      `json:"campaign_id,omitempty"`
	CardID     string      `json:"card_id,omitempty"`
	Data       interface{} `json:"data"`
}

// WSHub captures the websocket fanout behavior needed by the executor.
type WSHub interface {
	Broadcast(event *WSEvent)
	BroadcastToCampaign(campaignID string, event *WSEvent)
}

type Producer interface {
	Publish(ctx context.Context, key string, message interface{}) (*pipeline.PublishFuture, error)
	Close() error
}

// CardStateWriter writes card state changes directly to ScyllaDB.
type CardStateWriter interface {
	WriteCardState(ctx context.Context, ev pipeline.CardStateChange) (*pipeline.PublishFuture, error)
}

// Service is the executor service type.
type Service = CardWorker

// NewService constructs the executor service.
func NewService(database *gorm.DB, store CoordinationStore, leases LeaseStore, responseTimeout time.Duration, ks keystore.KeyStore, cp keystore.CryptoProvider, smsProducer, logProducer, eventProducer Producer, cardState CardStateWriter, counterStore CounterStore, wsHub WSHub, logger *zap.Logger) *Service {
	return NewCardWorker(database, store, leases, responseTimeout, ks, cp, smsProducer, logProducer, eventProducer, cardState, counterStore, wsHub, logger)
}

// LeaseStore serialises campaigns per card: a card exchanges with one
// campaign at a time; the others wait with the card "queued".
type LeaseStore interface {
	// Acquire takes the card for campaignID (free, already its own, or a
	// stale lease); otherwise returns false and the holding campaign.
	Acquire(ctx context.Context, cardID, campaignID string) (bool, string, error)
	Release(ctx context.Context, cardID, campaignID string) error
	// NextQueued is the waiting campaign that started first, or nil.
	NextQueued(ctx context.Context, cardID string) (*QueuedCard, error)
	// ReadyQueued lists queued cards that could go now (missed wake-ups).
	ReadyQueued(ctx context.Context) ([]QueuedCard, error)
	// Overdue lists cards waiting longer than timeout for a report or PoR.
	Overdue(ctx context.Context, timeout time.Duration) ([]OverdueCard, error)
}

// QueuedCard is a card waiting in a campaign for its turn.
type QueuedCard struct {
	CampaignID string `gorm:"column:campaign_id"`
	CardID     string `gorm:"column:card_id"`
	Step       int    `gorm:"column:step"`
	RetryCount int    `gorm:"column:retry_count"`
}

// OverdueCard is a card that waits too long for an answer to MsgID.
type OverdueCard struct {
	CampaignID string `gorm:"column:campaign_id"`
	CardID     string `gorm:"column:card_id"`
	MsgID      string `gorm:"column:msg_id"`
	Status     string `gorm:"column:status"`
}
