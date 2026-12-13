package controlplane

import (
	"context"
	"fmt"

	"gorm.io/gorm"
)

// ApplyMessageRetention sets the TimescaleDB retention policy of the message
// log: chunks older than days are dropped by TimescaleDB's job; 0 removes the
// policy. Campaign results keep each card's last PoR either way.
func ApplyMessageRetention(ctx context.Context, database *gorm.DB, days int) error {
	return database.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`SELECT remove_retention_policy('message_history', if_exists => true)`).Error; err != nil {
			return fmt.Errorf("remove the message retention policy: %w", err)
		}
		if days == 0 {
			return nil
		}
		if err := tx.Exec(`SELECT add_retention_policy('message_history', make_interval(days => ?))`, days).Error; err != nil {
			return fmt.Errorf("add the message retention policy: %w", err)
		}
		return nil
	})
}
