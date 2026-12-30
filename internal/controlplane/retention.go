package controlplane

import (
	"context"
	"fmt"
	"time"

	"go.uber.org/zap"
	"gorm.io/gorm"
)

const retentionInterval = time.Hour

// retentionLock lets one engine at a time drop chunks.
const retentionLock = 74211

// RunRetention drops old messages and card states, now and every hour until
// ctx ends.
func RunRetention(ctx context.Context, database *gorm.DB, logger *zap.Logger) {
	t := time.NewTicker(retentionInterval)
	defer t.Stop()
	for {
		if err := ApplyRetention(ctx, database); err != nil && ctx.Err() == nil {
			logger.Error("old messages and card states not dropped", zap.Error(err))
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// ApplyRetention drops the chunks (days) of message_events and card_states
// that are older than the settings say; 0 days keeps everything. Nothing from
// the start of the oldest unfinished campaign on is dropped, whatever the
// setting: its engine still reads it. TimescaleDB's own retention policy
// knows only the age.
func ApplyRetention(ctx context.Context, database *gorm.DB) error {
	return database.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var mine bool
		if err := tx.Raw("SELECT pg_try_advisory_xact_lock(?)", retentionLock).Scan(&mine).Error; err != nil || !mine {
			return err
		}
		s, err := loadSettings(ctx, tx)
		if err != nil {
			return err
		}
		for table, days := range map[string]int{"message_events": s.MessageRetentionDays, "card_states": s.CardStateRetentionDays} {
			if days == 0 {
				continue
			}
			if err := tx.Exec(`SELECT drop_chunks(?::regclass, older_than => LEAST(now() - make_interval(days => ?),
				(SELECT min(COALESCE(started_at, created_at)) - INTERVAL '1 hour' FROM campaigns WHERE status IN ('running', 'paused'))))`,
				table, days).Error; err != nil {
				return fmt.Errorf("drop old chunks of %s: %w", table, err)
			}
		}
		return nil
	})
}
