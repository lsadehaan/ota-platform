package pipeline

import (
	"context"
	"fmt"
	"sync/atomic"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
)

// SMSProducer sends SendSMSMessage to a channel, satisfying executor.Producer.
type SMSProducer struct {
	ch     chan<- SendSMSMessage
	outbox *Outbox
}

func NewSMSProducer(ch chan<- SendSMSMessage, outbox *Outbox) *SMSProducer {
	return &SMSProducer{ch: ch, outbox: outbox}
}

func (p *SMSProducer) Publish(ctx context.Context, message interface{}) error {
	msg, ok := message.(SendSMSMessage)
	if !ok {
		return fmt.Errorf("SMSProducer: expected SendSMSMessage, got %T", message)
	}
	p.outbox.Add(msg.MsgID, msg.CampaignID, len(msg.Parts))
	select {
	case p.ch <- msg:
		return nil
	case <-ctx.Done():
		p.outbox.Done(msg.MsgID)
		return ctx.Err()
	}
}

func (p *SMSProducer) Close() error { return nil }

// LogProducer sends MessageEvent to the message's channel, satisfying
// executor.Producer. Non-blocking: drops events when the channel is full rather
// than stalling the executor hot path (which cascades into SMPP backpressure and
// throughput collapse).
type LogProducer struct {
	shards   MessageLogShards
	dropped  atomic.Int64
	disabled bool
}

// NewLogProducer creates a LogProducer. A disabled one discards all events
// (no channel writes, no Postgres load; ENGINE_MSG_LOG_DISABLED=true).
func NewLogProducer(shards MessageLogShards, disabled bool) *LogProducer {
	return &LogProducer{shards: shards, disabled: disabled}
}

func (p *LogProducer) Publish(ctx context.Context, message interface{}) error {
	if p.disabled {
		return nil
	}
	msg, ok := message.(MessageEvent)
	if !ok {
		return fmt.Errorf("LogProducer: expected MessageEvent, got %T", message)
	}
	select {
	case p.shards.For(logKey(&msg)) <- msg:
		return nil
	default:
		p.dropped.Add(1)
		return nil
	}
}

// logKey is the message whose channel the event takes: its own, for an MO that
// of the MT it answers. So the MO is stored before the answer that names it.
func logKey(ev *MessageEvent) string {
	if ev.MTID != "" {
		return ev.MTID
	}
	return ev.MessageID
}

// PublishDurable queues the event, waiting for room instead of dropping it,
// and returns once it is committed.
func (p *LogProducer) PublishDurable(ctx context.Context, event MessageEvent) error {
	if p.disabled {
		return nil
	}
	done := make(chan error, 1)
	event.Done = done
	select {
	case p.shards.For(logKey(&event)) <- event:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Dropped returns the total number of dropped message log events.
func (p *LogProducer) Dropped() int64 {
	return p.dropped.Load()
}

// RegisterDropMetric registers an OTel gauge that reports dropped message log events.
func (p *LogProducer) RegisterDropMetric() {
	meter := otel.Meter("ota-engine")
	_, _ = meter.Int64ObservableGauge("ota.bus.message_log_dropped",
		metric.WithDescription("Total message log events dropped due to channel backpressure"),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			o.Observe(p.dropped.Load())
			return nil
		}),
	)
}

func (p *LogProducer) Close() error { return nil }
