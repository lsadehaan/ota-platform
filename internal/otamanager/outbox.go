package otamanager

import (
	"context"
	"time"

	"go.uber.org/zap"
	"gorm.io/gorm"

	"ota-platform/internal/db"
	kafkapkg "ota-platform/internal/kafka"
)

// OutboxPublisher polls the outbox table and publishes unpublished events to Kafka.
type OutboxPublisher struct {
	db           *gorm.DB
	producer     *kafkapkg.Producer // producer for card-events topic
	logger       *zap.Logger
	pollInterval time.Duration
	batchSize    int
}

// NewOutboxPublisher creates a new OutboxPublisher with default poll interval and batch size.
func NewOutboxPublisher(database *gorm.DB, producer *kafkapkg.Producer, logger *zap.Logger) *OutboxPublisher {
	return &OutboxPublisher{
		db:           database,
		producer:     producer,
		logger:       logger,
		pollInterval: 100 * time.Millisecond,
		batchSize:    500,
	}
}

// Start runs the outbox polling loop until ctx is cancelled.
func (op *OutboxPublisher) Start(ctx context.Context) {
	ticker := time.NewTicker(op.pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			op.publishBatch(ctx)
		}
	}
}

func (op *OutboxPublisher) publishBatch(ctx context.Context) {
	var rows []db.Outbox
	if err := op.db.WithContext(ctx).
		Where("published = ?", false).
		Order("created_at ASC").
		Limit(op.batchSize).
		Find(&rows).Error; err != nil {
		op.logger.Error("failed to query outbox", zap.Error(err))
		return
	}

	if len(rows) == 0 {
		return
	}

	for _, row := range rows {
		if err := op.producer.PublishRaw(ctx, row.Key, row.Payload); err != nil {
			op.logger.Error("failed to publish outbox event",
				zap.String("id", row.ID.String()),
				zap.Error(err),
			)
			return // stop batch on first failure, retry next poll
		}

		// Mark as published.
		op.db.WithContext(ctx).Model(&row).Update("published", true)
	}

	op.logger.Debug("published outbox batch", zap.Int("count", len(rows)))
}

// Cleanup deletes published outbox rows older than the given duration.
func (op *OutboxPublisher) Cleanup(ctx context.Context, olderThan time.Duration) (int64, error) {
	result := op.db.WithContext(ctx).
		Where("published = ? AND created_at < ?", true, time.Now().Add(-olderThan)).
		Delete(&db.Outbox{})
	return result.RowsAffected, result.Error
}
