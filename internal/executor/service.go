package executor

import (
	"context"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"time"

	"ota-platform/internal/execstate"
	"ota-platform/internal/keystore"
	"ota-platform/internal/pipeline"
)

// CoordinationStore captures the coordination operations the executor depends on.
type CoordinationStore interface {
	GetCampaignStatus(ctx context.Context, campaignID string) (string, error)
	// Card state is per (campaign, card).
	SetCardState(ctx context.Context, campaignID, cardID string, state *execstate.CardState) error
	GetCardState(ctx context.Context, campaignID, cardID string) (*execstate.CardState, error)
	GetCachedProfile(ctx context.Context, profileID string, out interface{}) error
	CacheProfile(ctx context.Context, profileID string, profile interface{}) error
	GetCachedCampaignParams(ctx context.Context, campaignID string) (*execstate.CampaignParams, error)
	CacheCampaignParams(ctx context.Context, campaignID string, params *execstate.CampaignParams) error
	GetCampaignCommands(ctx context.Context, campaignID string) ([]execstate.CampaignCommandCache, error)
	CacheCampaignCommands(ctx context.Context, campaignID string, cmds []execstate.CampaignCommandCache) error
	// EvictCardState forgets a card whose final state is stored.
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

// EventQueue takes the card events the engine raises itself (resends, next
// steps, timeouts, queued cards whose turn came), each due at a time. Push
// never blocks.
type EventQueue interface {
	Push(ev pipeline.CardEvent, at time.Time)
}

type Producer interface {
	Publish(ctx context.Context, message interface{}) error
	Close() error
}

// MessageLog queues message events (pipeline.MessageEvent).
type MessageLog interface {
	Producer
	// PublishDurable queues the action and returns once it is committed.
	PublishDurable(ctx context.Context, event pipeline.MessageEvent) error
}

// CardStateWriter queues card state changes for the batched Postgres writer.
type CardStateWriter interface {
	WriteCardState(ctx context.Context, ev pipeline.CardStateChange) error
	// WriteCardStateDurable returns once the change is committed.
	WriteCardStateDurable(ctx context.Context, ev pipeline.CardStateChange) error
}

// Service is the executor service type.
type Service = CardWorker

// NewService constructs the executor service.
func NewService(database *gorm.DB, store CoordinationStore, leases LeaseStore, responseTimeout time.Duration, ks keystore.KeyStore, cp keystore.CryptoProvider, smsProducer Producer, logProducer MessageLog, events EventQueue, throttle *pipeline.Throttle, cardState CardStateWriter, counterStore CounterStore, wsHub WSHub, logger *zap.Logger) *Service {
	return NewCardWorker(database, store, leases, responseTimeout, ks, cp, smsProducer, logProducer, events, throttle, cardState, counterStore, wsHub, logger)
}

// LeaseStore says which cards are this engine's, and serialises campaigns per
// card: a card exchanges with one campaign at a time; the others wait with the
// card "queued".
type LeaseStore interface {
	// Enter starts work on a card. It returns false if another engine owns the
	// card; else this one keeps it until leave is called.
	Enter(cardID string) (leave func(), ok bool)
	// Acquire takes the card for campaignID if it is free; otherwise it
	// returns false and the campaign to wait for.
	Acquire(ctx context.Context, cardID, campaignID string) (bool, string, error)
	Release(ctx context.Context, cardID, campaignID string) error
	// TakeStored returns what an earlier engine stored of the answers to the
	// card's last message and did not get to apply, once.
	TakeStored(cardID string) []pipeline.CardEvent
	// KeepStored puts them back.
	KeepStored(answers []pipeline.CardEvent)
	// CardsWithStored lists the cards that have such answers.
	CardsWithStored() []string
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
