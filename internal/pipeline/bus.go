package pipeline

import (
	"context"
	"hash/fnv"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"

	"ota-platform/internal/cardgroup"
)

type Bus struct {
	// ActivateCh carries the planner's cards; FollowUps the events the
	// engine raises itself. The activate workers serve FollowUps first.
	ActivateCh chan CardEvent
	FollowUps  *EventQueue
	SendSMSCh  chan SendSMSMessage
	DLRCh      chan CardEvent
	MOCh       chan CardEvent
	MessageLog MessageLogShards
	CardStates CardStateShards
	// MessageLogOff: nothing is written to the message log.
	MessageLogOff bool
}

// CardStateShards are the card state channels, one per state writer. A card
// group always goes to the same writer: the changes of a card stay in order,
// and no two writers wait for each other on a group's row in campaign_totals.
type CardStateShards []chan CardStateChange

// For returns the channel for the card with this id.
func (s CardStateShards) For(cardID string) chan<- CardStateChange {
	id, _ := uuid.Parse(cardID) // the writer reports a bad id
	return s[int(cardgroup.Of(id))%len(s)]
}

// Len returns the changes queued in all of them.
func (s CardStateShards) Len() int {
	n := 0
	for _, ch := range s {
		n += len(ch)
	}
	return n
}

// MessageLogShards are the message log channels, one per message writer.
// Every event of one message goes to the same one, so they are stored in
// order: who sees a later event also sees the message.
type MessageLogShards []chan MessageEvent

// For returns the channel for the message with this id.
func (s MessageLogShards) For(id string) chan<- MessageEvent {
	h := fnv.New32a()
	_, _ = h.Write([]byte(id))
	return s[h.Sum32()%uint32(len(s))]
}

// Len returns the events queued in all of them.
func (s MessageLogShards) Len() int {
	n := 0
	for _, ch := range s {
		n += len(ch)
	}
	return n
}

// BusConfig sizes the channels.
type BusConfig struct {
	Events         int // buffer of the activations and of the sends
	Inbound        int // buffer of the receipts and of the answers: what is in it is lost in a crash
	MessageLog     int // buffer of the message log, over all writers
	MessageWriters int // message log channels, one per writer
	CardStates     int // buffer of the card states, over all writers
	StateWriters   int // card state channels, one per writer
	MessageLogOff  bool
}

func NewBus(cfg BusConfig) *Bus {
	msgLog := make(MessageLogShards, cfg.MessageWriters)
	for i := range msgLog {
		msgLog[i] = make(chan MessageEvent, max(cfg.MessageLog/len(msgLog), 1))
	}
	states := make(CardStateShards, cfg.StateWriters)
	for i := range states {
		states[i] = make(chan CardStateChange, max(cfg.CardStates/len(states), 1))
	}
	return &Bus{
		ActivateCh:    make(chan CardEvent, cfg.Events),
		FollowUps:     NewEventQueue(),
		SendSMSCh:     make(chan SendSMSMessage, cfg.Events),
		DLRCh:         make(chan CardEvent, cfg.Inbound),
		MOCh:          make(chan CardEvent, cfg.Inbound),
		MessageLog:    msgLog,
		CardStates:    states,
		MessageLogOff: cfg.MessageLogOff,
	}
}

// Drain returns once all card states and message events that were queued before
// are committed.
func (b *Bus) Drain(ctx context.Context) error {
	done := make(chan error, len(b.CardStates)+len(b.MessageLog))
	for _, ch := range b.CardStates {
		select {
		case ch <- CardStateChange{Done: done}:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	for _, ch := range b.MessageLog {
		select {
		case ch <- MessageEvent{Done: done}:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	for range cap(done) {
		select {
		case err := <-done:
			if err != nil {
				return err
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (b *Bus) Close() {
	close(b.ActivateCh)
	close(b.SendSMSCh)
	close(b.DLRCh)
	close(b.MOCh)
	for _, ch := range b.MessageLog {
		close(ch)
	}
	for _, ch := range b.CardStates {
		close(ch)
	}
}

// RegisterMetrics registers OTel Int64ObservableGauge instruments that report
// the current depth (len) of every Bus channel.
func (b *Bus) RegisterMetrics() {
	meter := otel.Meter("ota-engine")

	mustGauge := func(name, desc string, cb metric.Int64Callback) {
		_, _ = meter.Int64ObservableGauge(name,
			metric.WithDescription(desc),
			metric.WithInt64Callback(cb),
		)
	}

	mustGauge("ota.bus.activate_ch_depth", "Depth of ActivateCh channel",
		func(_ context.Context, o metric.Int64Observer) error {
			o.Observe(int64(len(b.ActivateCh)))
			return nil
		})
	mustGauge("ota.bus.follow_ups_depth", "Events the engine raised itself, due or not",
		func(_ context.Context, o metric.Int64Observer) error {
			o.Observe(int64(b.FollowUps.Len()))
			return nil
		})
	mustGauge("ota.bus.send_sms_ch_depth", "Depth of SendSMSCh channel",
		func(_ context.Context, o metric.Int64Observer) error {
			o.Observe(int64(len(b.SendSMSCh)))
			return nil
		})
	mustGauge("ota.bus.dlr_ch_depth", "Depth of DLRCh channel",
		func(_ context.Context, o metric.Int64Observer) error {
			o.Observe(int64(len(b.DLRCh)))
			return nil
		})
	mustGauge("ota.bus.mo_ch_depth", "Depth of MOCh channel",
		func(_ context.Context, o metric.Int64Observer) error {
			o.Observe(int64(len(b.MOCh)))
			return nil
		})
	mustGauge("ota.bus.message_log_ch_depth", "Depth of the message log channels",
		func(_ context.Context, o metric.Int64Observer) error {
			o.Observe(int64(b.MessageLog.Len()))
			return nil
		})
	mustGauge("ota.bus.card_state_ch_depth", "Depth of the card state channels",
		func(_ context.Context, o metric.Int64Observer) error {
			o.Observe(int64(b.CardStates.Len()))
			return nil
		})
}

// ChannelDepths returns the current depth of every Bus channel.
func (b *Bus) ChannelDepths() map[string]int {
	return map[string]int{
		"activate":    len(b.ActivateCh),
		"follow_ups":  b.FollowUps.Len(),
		"send_sms":    len(b.SendSMSCh),
		"dlr":         len(b.DLRCh),
		"mo":          len(b.MOCh),
		"message_log": b.MessageLog.Len(),
		"card_state":  b.CardStates.Len(),
	}
}
