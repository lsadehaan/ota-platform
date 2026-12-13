package pipeline

import (
	"context"
	"sync"
)

// LinkGate holds new SMS while sending on the SMSC link is switched off. The
// planner waits at the gate before it hands a card to the executor, and the
// executor defers activations while it is closed; the SMPP bind stays up, so
// receipts and answers of SMS already sent still come in.
type LinkGate struct {
	mu     sync.Mutex
	off    bool
	opened chan struct{} // closed when sending is switched back on
}

// NewLinkGate returns an open gate (sending on).
func NewLinkGate() *LinkGate {
	return &LinkGate{}
}

// Set switches sending on (off false) or off.
func (g *LinkGate) Set(off bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if off == g.off {
		return
	}
	g.off = off
	if off {
		g.opened = make(chan struct{})
	} else {
		close(g.opened)
	}
}

// Off says whether sending is switched off.
func (g *LinkGate) Off() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.off
}

// Wait returns once sending is on, or with the context's error.
func (g *LinkGate) Wait(ctx context.Context) error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	off, opened := g.off, g.opened
	g.mu.Unlock()
	if !off {
		return nil
	}
	select {
	case <-opened:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
