package otamanager

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"ota-platform/internal/db"
	kafkapkg "ota-platform/internal/kafka"
)

// LogWriter consumes message-log events from Kafka and batch-writes them to PostgreSQL.
type LogWriter struct {
	db       *gorm.DB
	consumer *kafkapkg.Consumer
	logger   *zap.Logger

	incoming      chan kafkapkg.MessageLogAction
	batchSize     int
	flushInterval time.Duration
}

// NewLogWriter creates a new LogWriter that consumes from the message-log Kafka topic.
func NewLogWriter(database *gorm.DB, brokers []string, logger *zap.Logger) *LogWriter {
	lw := &LogWriter{
		db:            database,
		logger:        logger,
		incoming:      make(chan kafkapkg.MessageLogAction, 5000),
		batchSize:     500,
		flushInterval: 100 * time.Millisecond,
	}

	lw.consumer = kafkapkg.NewConsumer(
		brokers,
		"message-log",
		"log-writers",
		lw.handleMessage,
		logger.Named("log-consumer"),
	)

	return lw
}

// Start launches the consumer and batch writer goroutines.
func (lw *LogWriter) Start(ctx context.Context) {
	go lw.batchWriteLoop(ctx)

	if err := lw.consumer.Start(ctx); err != nil {
		lw.logger.Error("log writer consumer stopped", zap.Error(err))
	}
}

func (lw *LogWriter) handleMessage(ctx context.Context, key []byte, value []byte) error {
	var action kafkapkg.MessageLogAction
	if err := json.Unmarshal(value, &action); err != nil {
		lw.logger.Error("unmarshal message log action", zap.Error(err))
		return nil // don't retry unmarshal errors
	}

	select {
	case lw.incoming <- action:
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}

func (lw *LogWriter) batchWriteLoop(ctx context.Context) {
	creates := make([]db.MessageLog, 0, lw.batchSize)
	updates := make([]kafkapkg.MessageLogAction, 0, 100)
	ticker := time.NewTicker(lw.flushInterval)
	defer ticker.Stop()

	flush := func() {
		if len(creates) > 0 {
			if err := lw.db.WithContext(ctx).CreateInBatches(&creates, lw.batchSize).Error; err != nil {
				lw.logger.Error("batch create message logs failed", zap.Int("count", len(creates)), zap.Error(err))
			}
			creates = creates[:0]
		}
		if len(updates) > 0 {
			for _, u := range updates {
				if u.ID != "" && u.Updates != nil {
					lw.db.WithContext(ctx).Model(&db.MessageLog{}).Where("id = ?", u.ID).Updates(u.Updates)
				}
			}
			updates = updates[:0]
		}
	}

	for {
		select {
		case action := <-lw.incoming:
			switch action.Action {
			case "create":
				if action.Log != nil {
					ml := lw.toMessageLog(action.Log)
					creates = append(creates, ml)
					if len(creates) >= lw.batchSize {
						flush()
					}
				}
			case "update":
				updates = append(updates, action)
				if len(updates) >= 100 {
					flush()
				}
			}
		case <-ticker.C:
			flush()
		case <-ctx.Done():
			flush() // final flush
			return
		}
	}
}

func (lw *LogWriter) toMessageLog(entry *kafkapkg.MessageLogEntry) db.MessageLog {
	ml := db.MessageLog{
		ID:        uuid.MustParse(entry.ID),
		CardID:    uuid.MustParse(entry.CardID),
		Direction: entry.Direction,
		Status:    entry.Status,
	}

	if entry.CampaignID != "" {
		cid := uuid.MustParse(entry.CampaignID)
		ml.CampaignID = &cid
	}
	if entry.RawPayload != "" {
		ml.RawPayload, _ = base64.StdEncoding.DecodeString(entry.RawPayload)
	}
	if entry.SecuredPayload != "" {
		ml.SecuredPayload, _ = base64.StdEncoding.DecodeString(entry.SecuredPayload)
	}
	if entry.CounterHex != "" {
		ml.CounterHex = &entry.CounterHex
	}
	if entry.SMPPMessageID != "" {
		ml.SMPPMessageID = &entry.SMPPMessageID
	}

	return ml
}

// Close closes the underlying Kafka consumer.
func (lw *LogWriter) Close() error {
	return lw.consumer.Close()
}
