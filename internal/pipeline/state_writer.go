package pipeline

import (
	"context"
)

// ChannelCardStateWriter satisfies executor.CardStateWriter by sending to a
// channel that the batched Postgres writers read.
type ChannelCardStateWriter struct {
	ch chan<- CardStateChange
}

func NewChannelCardStateWriter(ch chan<- CardStateChange) *ChannelCardStateWriter {
	return &ChannelCardStateWriter{ch: ch}
}

func (w *ChannelCardStateWriter) WriteCardState(ctx context.Context, ev CardStateChange) error {
	select {
	case w.ch <- ev:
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
