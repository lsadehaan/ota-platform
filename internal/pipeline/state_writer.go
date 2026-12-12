package pipeline

import (
	"context"
)

// ChannelCardStateWriter satisfies executor.CardStateWriter by sending to a channel.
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
