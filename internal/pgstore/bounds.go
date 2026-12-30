package pgstore

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Every query on card_states names a lower bound for updated_at, as a value:
// TimescaleDB then leaves the older chunks out when it plans. A bound that it
// only learns while running (a join with campaigns) does not reliably do that.

// clockSlack is how much older than its campaign's start a state can be, when
// the clocks of two engines differ.
const clockSlack = time.Hour

// CampaignSince is the lower bound for the states of a campaign.
func CampaignSince(ctx context.Context, conn *gorm.DB, campaign uuid.UUID) (time.Time, error) {
	return since(ctx, conn, "id = ?", campaign)
}

// unfinishedSince is the lower bound for the states of every campaign that
// runs or is paused.
func unfinishedSince(ctx context.Context, conn *gorm.DB) (time.Time, error) {
	return since(ctx, conn, "status IN ('running', 'paused')")
}

func since(ctx context.Context, conn *gorm.DB, where string, args ...any) (time.Time, error) {
	var start *time.Time
	if err := conn.WithContext(ctx).Raw("SELECT min(COALESCE(started_at, created_at)) FROM campaigns WHERE "+where, args...).
		Row().Scan(&start); err != nil {
		return time.Time{}, fmt.Errorf("start of the campaign: %w", err)
	}
	if start == nil {
		return time.Now(), nil // no campaign, no states
	}
	return start.Add(-clockSlack), nil
}
