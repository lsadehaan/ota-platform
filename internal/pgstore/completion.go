package pgstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"ota-platform/internal/db"
	"ota-platform/internal/store"
)

// CampaignsDone returns the running campaigns whose totals show no open card.
func (s *QueryStore) CampaignsDone(ctx context.Context) ([]uuid.UUID, error) {
	var ids []uuid.UUID
	if err := s.db.WithContext(ctx).Raw(`
		SELECT s.campaign_id FROM campaign_stats s
		WHERE s.campaign_id = ANY(ARRAY(SELECT id FROM campaigns WHERE status = 'running'))
		  AND s.total > 0 AND s.pending + s.queued + s.in_progress = 0`).Scan(&ids).Error; err != nil {
		return nil, fmt.Errorf("campaigns without open cards: %w", err)
	}
	return ids, nil
}

// FinishCampaign sets the final status of a running campaign without open
// cards: completed (all of them), failed (all of them) or
// completed_with_errors. It returns "" if the campaign does not run or has
// open cards after all.
func (s *QueryStore) FinishCampaign(ctx context.Context, id uuid.UUID) (string, store.CampaignStats, error) {
	var status string
	var stats store.CampaignStats
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// A retry takes the same lock before it changes cards.
		var camp db.Campaign
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("status").Take(&camp, "id = ?", id).Error
		if errors.Is(err, gorm.ErrRecordNotFound) || err == nil && camp.Status != "running" {
			return nil
		} else if err != nil {
			return err
		}
		if stats, err = NewQueryStore(tx).CampaignStats(ctx, id); err != nil {
			return err
		}
		if stats.Total == 0 || stats.Pending+stats.Queued+stats.InProgress > 0 {
			return nil
		}
		states, err := CountCampaign(ctx, tx, id)
		if err != nil {
			return err
		}
		if states != stats {
			return &store.TotalsError{Totals: stats, States: states}
		}
		status = "completed_with_errors"
		switch {
		case stats.Completed == stats.Total:
			status = "completed"
		case stats.Completed == 0 && stats.Failed > 0 && stats.Unknown == 0:
			status = "failed"
		}
		return tx.Model(&db.Campaign{}).Where("id = ?", id).
			Updates(map[string]any{"status": status, "completed_at": time.Now()}).Error
	})
	if err != nil {
		return "", stats, err
	}
	return status, stats, nil
}
