package controlplane

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"ota-platform/internal/execstate"
	"ota-platform/internal/store"
)

// CoordinationStore captures the coordination operations required by the control plane.
type CoordinationStore interface {
	CacheCampaignCommands(ctx context.Context, campaignID string, cmds []execstate.CampaignCommandCache) error
	SetCampaignStatus(ctx context.Context, campaignID, status string) error
	// ForgetCardState makes the executor read the card's state from the
	// database again.
	ForgetCardState(campaignID, cardID string)
}

// QueryStore reads campaign card states and message history, and appends the
// card states the control plane owns (initial, aborted, retried). Methods
// with a tx argument run in the caller's transaction (nil = standalone).
type QueryStore interface {
	CampaignStats(ctx context.Context, campaignID uuid.UUID) (store.CampaignStats, error)
	CampaignStatsBatch(ctx context.Context, campaignIDs []uuid.UUID) (map[uuid.UUID]store.CampaignStats, error)
	ListCampaignCards(ctx context.Context, filter store.CampaignCardFilter) ([]store.CampaignCardView, int64, error)
	ListCardStates(ctx context.Context, tx *gorm.DB, campaignID uuid.UUID, statuses []string) ([]store.CardStateView, error)
	InitializeCampaign(ctx context.Context, tx *gorm.DB, campaignID uuid.UUID, cardIDs []uuid.UUID, initialStep int, updatedAt time.Time) error
	AbortCampaign(ctx context.Context, tx *gorm.DB, campaignID uuid.UUID, updatedAt time.Time) (int, error)
	ResetFailedCards(ctx context.Context, tx *gorm.DB, campaignID uuid.UUID, step int, updatedAt time.Time) ([]uuid.UUID, error)
	CampaignSince(ctx context.Context, campaign uuid.UUID) (time.Time, error)
	MessagePoRs(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]json.RawMessage, error)
	GetCardState(ctx context.Context, cardID uuid.UUID) (*store.CardStateRecord, error)
	GetMessage(ctx context.Context, msgID uuid.UUID) (*store.MessageRecord, error)
	ListMessages(ctx context.Context, filter store.MessageFilter) ([]store.MessageRecord, int64, error)
	RecentActivity(ctx context.Context, limit int) ([]store.MessageRecord, error)
	MessageMetrics(ctx context.Context, since time.Time) (store.MessageMetrics, error)
	CampaignThroughput(ctx context.Context, campaignID uuid.UUID, since time.Time) ([]store.ThroughputPoint, error)
	MinuteThroughput(ctx context.Context) ([]store.ThroughputPoint, error)
	ErrorSummary(ctx context.Context, since time.Time, campaignID *uuid.UUID) (store.ErrorSummary, error)
}

// ChannelStats provides pipeline channel depth information.
type ChannelStats interface {
	ChannelDepths() map[string]int
}

// CounterReader reads card counters.
type CounterReader interface {
	GetCountersByCard(ctx context.Context, cardID string) ([]store.CardCounterRecord, error)
}

// CounterEvicter drops the counters of a card cached in this process (the
// executor's counter store), so the next send reads the stored value.
type CounterEvicter interface {
	EvictCard(cardID string)
}
