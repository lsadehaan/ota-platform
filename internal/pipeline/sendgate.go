package pipeline

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/metric"
	"go.uber.org/zap"
)

// SendGate holds back the SMS that are ready to go while the SMSC is full, so
// that they wait here and not there (docs/sending-rate.md). The SMSC says how
// full it is in each answer. While the gate is closed it is asked.
type SendGate struct {
	link   SMSCLoad
	capped func() bool // there is a rate cap
	held   func(bool)  // told when nothing has passed for a while, and when it does again
	logger *zap.Logger

	waiting  atomic.Int64
	lastPass atomic.Int64 // Unix nanoseconds
	heldFor  atomic.Int64 // nanoseconds in which SMS waited here
	ask      chan struct{}

	mu    sync.Mutex
	again chan struct{} // closed when those that wait should look again
}

// SMSCLoad is the link to an SMSC that can say how full it is.
type SMSCLoad interface {
	ActiveConnections() int
	// Congestion is the last congestion_state (negative: the SMSC does not
	// report it) and when it came, zero if nothing is known yet.
	Congestion() (state int, at time.Time)
	// EnquireLink asks for it, and returns when the answers are there.
	EnquireLink(timeout time.Duration)
}

// Why SMS wait at the gate.
const (
	HeldByLoad     = "smsc_load"      // the SMSC is full
	HeldByNoSignal = "no_load_signal" // it does not say how full it is, and there is no rate cap
)

const (
	nearlyCongested = 90 // SMPP 5.0 4.8.4.18
	loadKnownFor    = 2 * time.Second
	askEvery        = 100 * time.Millisecond
	askTimeout      = 10 * time.Second
	holdAfter       = 2 * time.Second // then the cards wait, not only their SMS
)

// ErrGateClosed: the engine stops, the SMS was not sent.
var ErrGateClosed = errors.New("the engine is stopping")

// NewSendGate creates a gate in front of link. held may be nil.
func NewSendGate(link SMSCLoad, capped func() bool, held func(bool), logger *zap.Logger) *SendGate {
	if held == nil {
		held = func(bool) {}
	}
	g := &SendGate{link: link, capped: capped, held: held, logger: logger, ask: make(chan struct{}, 1), again: make(chan struct{})}
	g.lastPass.Store(time.Now().UnixNano())
	return g
}

// look says whether an SMS may go now, and if not why ("" while the answer is
// on its way).
func (g *SendGate) look() (open bool, reason string) {
	if g.link.ActiveConnections() == 0 {
		return true, "" // sending says what to do without a link
	}
	state, at := g.link.Congestion()
	switch {
	case at.IsZero():
		return false, ""
	case state < 0 && g.capped():
		return true, ""
	case state < 0:
		return false, HeldByNoSignal
	case state >= nearlyCongested:
		return false, HeldByLoad
	case time.Since(at) > loadKnownFor:
		return false, ""
	}
	return true, ""
}

// Open says whether an SMS may go now.
func (g *SendGate) Open() bool {
	open, _ := g.look()
	return open
}

// Reason is why SMS have to wait now, "" if they do not or if none does.
func (g *SendGate) Reason() string {
	_, reason := g.look()
	if reason == HeldByLoad && g.waiting.Load() == 0 {
		return ""
	}
	return reason
}

// Waiting is how many SMS wait at the gate.
func (g *SendGate) Waiting() int64 { return g.waiting.Load() }

// Signal reports the last congestion_state; known is false if there is none.
func (g *SendGate) Signal() (state int, known bool) {
	state, at := g.link.Congestion()
	return max(state, 0), state >= 0 && !at.IsZero()
}

// Wait returns when an SMS may go, or ErrGateClosed when stop is closed.
func (g *SendGate) Wait(stop <-chan struct{}) error {
	if open, _ := g.look(); open {
		g.lastPass.Store(time.Now().UnixNano())
		return nil
	}
	if g.waiting.Add(1) == 1 {
		g.lastPass.Store(time.Now().UnixNano()) // it has waited since now
	}
	defer g.waiting.Add(-1)
	for {
		g.mu.Lock()
		again := g.again
		g.mu.Unlock()
		if open, _ := g.look(); open {
			g.lastPass.Store(time.Now().UnixNano())
			return nil
		}
		select {
		case g.ask <- struct{}{}:
		default:
		}
		select {
		case <-again:
		case <-stop:
			return ErrGateClosed
		}
	}
}

// Run asks the SMSC while SMS wait and as long as nothing is known, until ctx
// ends.
func (g *SendGate) Run(ctx context.Context) {
	tick := time.NewTicker(askEvery)
	defer tick.Stop()
	last, warned, wasHeld := time.Now(), false, false
	for {
		_, at := g.link.Congestion()
		waits := g.waiting.Load() > 0
		if g.link.ActiveConnections() > 0 && (waits || at.IsZero()) {
			g.link.EnquireLink(askTimeout)
		}
		now := time.Now()
		if waits {
			g.heldFor.Add(int64(now.Sub(last)))
		}
		last = now
		reason := g.Reason()
		if none := reason == HeldByNoSignal; none != warned {
			if warned = none; none {
				g.logger.Warn("the SMSC does not report its load (SMPP 5.0 congestion_state) and there is no rate cap: nothing is sent until one is set")
			}
		}
		held := reason == HeldByNoSignal || g.waiting.Load() > 0 && now.Sub(time.Unix(0, g.lastPass.Load())) > holdAfter
		if held != wasHeld {
			g.held(held)
			wasHeld = held
		}
		g.mu.Lock()
		close(g.again)
		g.again = make(chan struct{})
		g.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-g.soon(): // the first that waits does not wait for the tick
		}
	}
}

// soon is the channel on which those that wait ask for an answer. Once the gate
// has been closed for a while the tick is enough.
func (g *SendGate) soon() <-chan struct{} {
	select {
	case <-g.ask: // from before the last answer
	default:
	}
	if g.waiting.Load() > 0 {
		return nil
	}
	return g.ask
}

// RegisterMetrics registers the gate's metrics.
func (g *SendGate) RegisterMetrics(m metric.Meter) error {
	signal, err := m.Int64ObservableGauge("ota.smsc.load_signal", metric.WithDescription("1: the SMSC reports how full it is, 0: it does not"))
	if err != nil {
		return err
	}
	state, err := m.Int64ObservableGauge("ota.smsc.congestion_state", metric.WithDescription("Last congestion_state of the SMSC, 90: nearly congested"))
	if err != nil {
		return err
	}
	held, err := m.Float64ObservableCounter("ota.smsc.held", metric.WithUnit("s"), metric.WithDescription("Time in which SMS that were ready waited because the SMSC was full"))
	if err != nil {
		return err
	}
	_, err = m.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		v, known := g.Signal()
		n := int64(0)
		if known {
			n = 1
			o.ObserveInt64(state, int64(v))
		}
		o.ObserveInt64(signal, n)
		o.ObserveFloat64(held, time.Duration(g.heldFor.Load()).Seconds())
		return nil
	}, signal, state, held)
	return err
}
