package kafka

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/segmentio/kafka-go"
	"go.uber.org/zap"
)

// Producer wraps a kafka-go writer for producing messages.
type Producer struct {
	writer *kafka.Writer
	logger *zap.Logger
}

// NewProducer creates a new Kafka producer for the given topic.
func NewProducer(brokers []string, topic string, logger *zap.Logger) *Producer {
	w := &kafka.Writer{
		Addr:         kafka.TCP(brokers...),
		Topic:        topic,
		Balancer:     &kafka.Hash{},
		RequiredAcks: kafka.RequireAll,
		Async:        false,
	}
	return &Producer{
		writer: w,
		logger: logger,
	}
}

// Publish sends a message with the given key (used for partitioning) and value
// (JSON-serializable). The value is marshalled to JSON before sending.
func (p *Producer) Publish(ctx context.Context, key string, value interface{}) error {
	data, err := json.Marshal(value)
	if err != nil {
		p.logger.Error("failed to marshal kafka message value",
			zap.String("key", key),
			zap.Error(err),
		)
		return fmt.Errorf("marshal kafka message: %w", err)
	}

	msg := kafka.Message{
		Key:   []byte(key),
		Value: data,
	}

	if err := p.writer.WriteMessages(ctx, msg); err != nil {
		p.logger.Error("failed to publish kafka message",
			zap.String("topic", p.writer.Topic),
			zap.String("key", key),
			zap.Error(err),
		)
		return fmt.Errorf("publish to %s: %w", p.writer.Topic, err)
	}

	p.logger.Debug("published kafka message",
		zap.String("topic", p.writer.Topic),
		zap.String("key", key),
		zap.Int("size", len(data)),
	)
	return nil
}

// Close flushes pending writes and closes the producer.
func (p *Producer) Close() error {
	p.logger.Info("closing kafka producer", zap.String("topic", p.writer.Topic))
	return p.writer.Close()
}
