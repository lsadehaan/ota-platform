package pipeline

import (
	"context"
)

// ChannelCardStateWriter satisfies executor.CardStateWriter by sending to a
// the channel of the batched Postgres writer that has the card's group.
type ChannelCardStateWriter struct {
	shards CardStateShards
}

func NewChannelCardStateWriter(shards CardStateShards) *ChannelCardStateWriter {
	return &ChannelCardStateWriter{shards: shards}
}

func (w *ChannelCardStateWriter) WriteCardState(ctx context.Context, ev CardStateChange) error {
	select {
	case w.shards.For(ev.CardID) <- ev:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// WriteCardStateDurable queues the change and returns once it is committed.
func (w *ChannelCardStateWriter) WriteCardStateDurable(ctx context.Context, ev CardStateChange) error {
	done := make(chan error, 1)
	ev.Done = done
	if err := w.WriteCardState(ctx, ev); err != nil {
		return err
	}
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}
