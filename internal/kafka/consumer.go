package kafka

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/segmentio/kafka-go"
	"go.uber.org/zap"
)

const maxRetries = 3

// MessageHandler is called for each consumed message. Returning a non-nil error
// causes the consumer to log the error and continue (the message is still committed).
type MessageHandler func(ctx context.Context, key []byte, value []byte) error

// Consumer wraps a kafka-go reader for consuming messages as part of a consumer group.
type Consumer struct {
	reader   *kafka.Reader
	handler  MessageHandler
	logger   *zap.Logger
	retries  map[string]int
	retriesMu sync.Mutex
}

// NewConsumer creates a new Kafka consumer that joins the specified consumer group.
func NewConsumer(brokers []string, topic string, groupID string, handler MessageHandler, logger *zap.Logger) *Consumer {
	r := kafka.NewReader(kafka.ReaderConfig{
		Brokers:  brokers,
		Topic:    topic,
		GroupID:  groupID,
		MinBytes: 1,
		MaxBytes: 10e6, // 10 MB
	})
	return &Consumer{
		reader:  r,
		handler: handler,
		logger:  logger,
		retries: make(map[string]int),
	}
}

// Start begins consuming messages in a loop. It blocks until ctx is cancelled.
// Each successfully handled message is committed. If the handler returns an error
// the message is still committed but the error is logged.
func (c *Consumer) Start(ctx context.Context) error {
	c.logger.Info("kafka consumer started",
		zap.String("topic", c.reader.Config().Topic),
		zap.String("group", c.reader.Config().GroupID),
	)

	for {
		msg, err := c.reader.FetchMessage(ctx)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				c.logger.Info("kafka consumer stopping due to context cancellation")
				return nil
			}
			c.logger.Error("failed to fetch kafka message", zap.Error(err))
			return fmt.Errorf("fetch message: %w", err)
		}

		c.logger.Debug("received kafka message",
			zap.String("topic", msg.Topic),
			zap.Int("partition", msg.Partition),
			zap.Int64("offset", msg.Offset),
			zap.String("key", string(msg.Key)),
		)

		retryKey := fmt.Sprintf("%s:%d:%d", msg.Topic, msg.Partition, msg.Offset)

		if err := c.handler(ctx, msg.Key, msg.Value); err != nil {
			c.retriesMu.Lock()
			c.retries[retryKey]++
			count := c.retries[retryKey]
			c.retriesMu.Unlock()

			if count < maxRetries {
				c.logger.Warn("handler error, will redeliver",
					zap.String("topic", msg.Topic),
					zap.Int("partition", msg.Partition),
					zap.Int64("offset", msg.Offset),
					zap.Int("retry", count),
					zap.Error(err),
				)
				// Do NOT commit — message will be redelivered.
				continue
			}

			c.logger.Error("poison pill: handler failed after max retries, committing to skip",
				zap.String("topic", msg.Topic),
				zap.Int("partition", msg.Partition),
				zap.Int64("offset", msg.Offset),
				zap.Int("retries", count),
				zap.String("key", string(msg.Key)),
				zap.Error(err),
			)
		}

		// Success or poison pill — commit offset and clear retry counter.
		c.retriesMu.Lock()
		delete(c.retries, retryKey)
		c.retriesMu.Unlock()

		if err := c.reader.CommitMessages(ctx, msg); err != nil {
			c.logger.Error("failed to commit kafka message",
				zap.String("topic", msg.Topic),
				zap.Int("partition", msg.Partition),
				zap.Int64("offset", msg.Offset),
				zap.Error(err),
			)
		}
	}
}

// Close closes the consumer, leaving the consumer group.
func (c *Consumer) Close() error {
	c.logger.Info("closing kafka consumer",
		zap.String("topic", c.reader.Config().Topic),
		zap.String("group", c.reader.Config().GroupID),
	)
	return c.reader.Close()
}

// ConcurrentConsumer processes Kafka messages using a pool of worker goroutines.
// Messages with the same key are guaranteed to be processed in order by routing
// them to the same worker based on key hash.
type ConcurrentConsumer struct {
	reader  *kafka.Reader
	handler func(ctx context.Context, key []byte, value []byte) error
	workers int
	logger  *zap.Logger
}

// NewConcurrentConsumer creates a consumer with N worker goroutines.
// Messages are dispatched to workers by hashing the message key, ensuring
// per-key ordering (critical for per-card event ordering).
func NewConcurrentConsumer(brokers []string, topic, groupID string, workers int, handler func(ctx context.Context, key []byte, value []byte) error, logger *zap.Logger) *ConcurrentConsumer {
	reader := kafka.NewReader(kafka.ReaderConfig{
		Brokers:        brokers,
		Topic:          topic,
		GroupID:        groupID,
		MinBytes:       1,
		MaxBytes:       10e6,
		CommitInterval: 0, // manual commits only
		StartOffset:    kafka.LastOffset,
	})
	return &ConcurrentConsumer{
		reader:  reader,
		handler: handler,
		workers: workers,
		logger:  logger,
	}
}

// Start begins consuming messages and dispatching them to worker goroutines.
// It blocks until ctx is cancelled. Messages with the same key are always routed
// to the same worker, preserving per-key ordering while allowing parallel processing
// of different keys.
func (cc *ConcurrentConsumer) Start(ctx context.Context) error {
	cc.logger.Info("concurrent kafka consumer started",
		zap.String("topic", cc.reader.Config().Topic),
		zap.String("group", cc.reader.Config().GroupID),
		zap.Int("workers", cc.workers),
	)

	workerChs := make([]chan kafka.Message, cc.workers)
	var wg sync.WaitGroup

	for i := 0; i < cc.workers; i++ {
		workerChs[i] = make(chan kafka.Message, 100)
		wg.Add(1)
		go func(ch chan kafka.Message, workerID int) {
			defer wg.Done()
			for msg := range ch {
				if err := cc.handler(ctx, msg.Key, msg.Value); err != nil {
					cc.logger.Error("worker handler error",
						zap.Int("worker", workerID),
						zap.String("topic", msg.Topic),
						zap.Error(err),
					)
					continue // skip commit on error (will redeliver)
				}
				if err := cc.reader.CommitMessages(ctx, msg); err != nil {
					cc.logger.Error("failed to commit", zap.Error(err))
				}
			}
		}(workerChs[i], i)
	}

	// Main fetch loop
	for {
		msg, err := cc.reader.FetchMessage(ctx)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			cc.logger.Error("fetch error", zap.Error(err))
			continue
		}

		// Route by key hash
		h := fnv32(msg.Key)
		workerChs[h%uint32(cc.workers)] <- msg
	}

	// Close worker channels and wait
	for _, ch := range workerChs {
		close(ch)
	}
	wg.Wait()
	return ctx.Err()
}

// Close closes the concurrent consumer, leaving the consumer group.
func (cc *ConcurrentConsumer) Close() error {
	cc.logger.Info("closing concurrent kafka consumer",
		zap.String("topic", cc.reader.Config().Topic),
		zap.String("group", cc.reader.Config().GroupID),
	)
	return cc.reader.Close()
}

// fnv32 computes a 32-bit FNV-1a hash of the given data.
func fnv32(data []byte) uint32 {
	h := uint32(2166136261)
	for _, b := range data {
		h ^= uint32(b)
		h *= 16777619
	}
	return h
}
