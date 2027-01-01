package cluster

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Engine is a running engine, as its row in the database says.
type Engine struct {
	ID        uuid.UUID
	Name      string
	URL       string // where the others call it; "": it works alone
	StartedAt time.Time
	Ready     bool // it can send
	Expired   bool // it did not renew its claim
	Groups    []int16
}

// Directory knows the engines and which of them has a card (pgstore.Owner).
type Directory interface {
	ID() uuid.UUID
	Engines() []Engine
	// Elsewhere returns the engine that owns the card, or nil if it is this one
	// or nobody has it at the moment.
	Elsewhere(cardID string) *Engine
	Mine(cardID string) bool
}

// Peers are the other engines.
type Peers struct {
	*Node
	Directory

	mu          sync.Mutex
	unreachable map[string]time.Time // engines that did not answer, by URL: until when they are not asked
}

// ErrUnreachable is returned for an engine that does not answer. It stopped or
// froze, and others take its cards when its claim ends.
var ErrUnreachable = errors.New("the engine that has the card does not answer")

const (
	// passOnTimeout is how long the owner of a card may take.
	passOnTimeout = 2 * time.Second
	// notAskedFor is how long an engine that did not answer is not asked: what
	// waits for it holds up what is for the others.
	notAskedFor = 3 * time.Second
)

// NewPeers connects the node to the engines of the directory. A lone engine
// (cfg nil) has no peers, and nobody can call it.
func NewPeers(cfg *Config, d Directory, logger *zap.Logger) *Peers {
	if cfg == nil {
		cfg = &Config{}
	}
	return &Peers{Node: New(*cfg, logger), Directory: d}
}

// First says whether this engine does what one engine has to do for all: it is
// the one that has run the longest. When that one dies or freezes, the next is
// first once its claim has ended. Two can be first for a moment, so what they do
// must bear being done twice.
func (p *Peers) First() bool {
	all := p.Engines()
	return len(all) == 0 || all[0].ID == p.ID()
}

// Others returns the other engines.
func (p *Peers) Others() []Engine {
	var out []Engine
	for _, e := range p.Engines() {
		if e.ID != p.ID() && e.URL != "" {
			out = append(out, e)
		}
	}
	return out
}

// PassOn calls name on the engine that owns the card. ErrRefused: nobody has it
// at the moment, which can change soon. ErrUnreachable: its engine is gone.
func (p *Peers) PassOn(ctx context.Context, cardID, name string, in any) error {
	e := p.Elsewhere(cardID)
	if e == nil {
		return fmt.Errorf("%w: no engine has the card at the moment", ErrRefused)
	}
	return p.ask(ctx, *e, name, in)
}

// Offer calls name on the other engines, one after the other, until one takes
// it.
func (p *Peers) Offer(ctx context.Context, name string, in any) (taken bool) {
	taken, _ = p.Find(ctx, name, in)
	return taken
}

// Find is Offer, and says with an error that an engine that could have taken it
// did not answer.
func (p *Peers) Find(ctx context.Context, name string, in any) (taken bool, err error) {
	for _, e := range p.Others() {
		switch aerr := p.ask(ctx, e, name, in); {
		case aerr == nil:
			return true, nil
		case !errors.Is(aerr, ErrRefused):
			err = aerr
		}
	}
	return false, err
}

// ask calls an engine that may have stopped or frozen a moment ago.
func (p *Peers) ask(ctx context.Context, e Engine, name string, in any) error {
	p.mu.Lock()
	until := p.unreachable[e.URL]
	p.mu.Unlock()
	if time.Now().Before(until) {
		return fmt.Errorf("%w: %s", ErrUnreachable, e.Name)
	}
	ctx, cancel := context.WithTimeout(ctx, passOnTimeout)
	defer cancel()
	err := p.Call(ctx, e.URL, name, in, nil)
	if err == nil || errors.Is(err, ErrRefused) || errors.Is(err, errFailed) {
		return err
	}
	p.mu.Lock()
	if p.unreachable == nil {
		p.unreachable = map[string]time.Time{}
	}
	p.unreachable[e.URL] = time.Now().Add(notAskedFor)
	p.mu.Unlock()
	return fmt.Errorf("%w: %s: %w", ErrUnreachable, e.Name, err)
}

// All calls name on all other engines at the same time and returns what went
// wrong. each, if not nil, says where an engine's answer goes.
func (p *Peers) All(ctx context.Context, name string, in any, each func(Engine) any) error {
	others := p.Others()
	errs := make([]error, len(others))
	outs := make([]any, len(others))
	if each != nil {
		for i, e := range others {
			outs[i] = each(e)
		}
	}
	var wg sync.WaitGroup
	for i, e := range others {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := p.Call(ctx, e.URL, name, in, outs[i]); err != nil {
				errs[i] = fmt.Errorf("engine %s: %w", e.Name, err)
			}
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

// Check is asked before an engine joins the others: they must be reachable and
// have the same key.
func (n *Node) Check(ctx context.Context, others []Engine) error {
	for _, e := range others {
		if err := n.Call(ctx, e.URL, "ping", nil, nil); err != nil {
			return fmt.Errorf("engine %s at %s cannot be called: %w", e.Name, e.URL, err)
		}
	}
	return nil
}
