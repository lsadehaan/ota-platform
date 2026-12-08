package controlplane

import (
	"context"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	redispkg "ota-platform/internal/redis"
	"ota-platform/internal/store"
)

// CoordinationStore captures the coordination operations required by the control plane.
type CoordinationStore interface {
	CacheCampaignCommands(ctx context.Context, campaignID string, cmds []redispkg.CampaignCommandCache) error
	SetCampaignStatus(ctx context.Context, campaignID, status string) error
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

// CardKeyWriter writes card key material to the key store.
type CardKeyWriter interface {
	WriteCardKeys(ctx context.Context, cardID string, encKey, authKey, kek []byte, profileID, msisdn string) error
	WriteCardKeysBatch(ctx context.Context, records []store.CardKeyRecord) error
	DeleteCardKeys(ctx context.Context, cardID string) error
	DeleteMSISDNMapping(ctx context.Context, msisdn string) error
}

// CounterReader reads card counters.
type CounterReader interface {
	GetCountersByCard(ctx context.Context, cardID string) ([]store.CardCounterRecord, error)
}
