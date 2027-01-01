package pipeline

import (
	"context"
	"sync"
)

// LinkGate holds new SMS while sending on the SMSC link is switched off,
// while there is no link, and while the SMSC takes nothing (SendGate). The planner waits at the gate before it hands a card
// to the executor, and the executor defers activations while it is closed. With
// the switch off the SMPP bind stays up, so receipts and answers of SMS already
// sent still come in.
type LinkGate struct {
	mu     sync.Mutex
	off    bool
	down   bool
	full   bool
	opened chan struct{} // while the gate is closed: closed when it opens
}

// NewLinkGate returns an open gate (sending on, the link up).
func NewLinkGate() *LinkGate {
	return &LinkGate{}
}

// Set switches sending on (off false) or off.
func (g *LinkGate) Set(off bool) {
	g.change(func() { g.off = off })
}

// SetLink says whether there is a link to the SMSC.
func (g *LinkGate) SetLink(up bool) {
	g.change(func() { g.down = !up })
}

// SetFull says whether the SMSC takes nothing now.
func (g *LinkGate) SetFull(full bool) {
	g.change(func() { g.full = full })
}

func (g *LinkGate) closed() bool { return g.off || g.down || g.full }

func (g *LinkGate) change(set func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	was := g.closed()
	set()
	switch closed := g.closed(); {
	case closed && !was:
		g.opened = make(chan struct{})
	case was && !closed:
		close(g.opened)
	}
}

// Closed says whether SMS have to wait.
func (g *LinkGate) Closed() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.closed()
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

// Wait returns once the gate is open, or with the context's error.
func (g *LinkGate) Wait(ctx context.Context) error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	closed, opened := g.closed(), g.opened
	g.mu.Unlock()
	if !closed {
		return nil
	}
	select {
	case <-opened:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
