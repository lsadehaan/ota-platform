package controlplane

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"

	"gorm.io/gorm"
)

// MessageRetentionDays reads OTA_MESSAGE_RETENTION_DAYS: how long the message
// log (message_history) keeps SMS, 0 (the default) for ever.
func MessageRetentionDays() (int, error) {
	v := strings.TrimSpace(os.Getenv("OTA_MESSAGE_RETENTION_DAYS"))
	if v == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 || n > 3650 {
		return 0, fmt.Errorf("OTA_MESSAGE_RETENTION_DAYS must be 0 (keep) to 3650 days, not %q", v)
	}
	return n, nil
}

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
