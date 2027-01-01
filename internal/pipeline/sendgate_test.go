package pipeline

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
)

// loadedSMSC is a link whose answers a test sets.
type loadedSMSC struct {
	mu    sync.Mutex
	conns int
	state int // what it answers
	last  int
	at    time.Time
	asked int
	mute  bool // it does not answer
}

func (l *loadedSMSC) set(f func()) { l.mu.Lock(); defer l.mu.Unlock(); f() }

func (l *loadedSMSC) ActiveConnections() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.conns
}

func (l *loadedSMSC) Congestion() (int, time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.last, l.at
}

func (l *loadedSMSC) EnquireLink(time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.asked++; !l.mute {
		l.last, l.at = l.state, time.Now()
	}
}

func startGate(t *testing.T, l *loadedSMSC, capped bool, held func(bool)) *SendGate {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	g := NewSendGate(l, func() bool { return capped }, held, zap.NewNop())
	done := make(chan struct{})
	go func() { g.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return g
}

// passes sends SMS at the gate until the test ends and counts them.
func passes(t *testing.T, g *SendGate) *atomic.Int64 {
	t.Helper()
	var n atomic.Int64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for g.Wait(stop) == nil {
				n.Add(1)
				select {
				case <-stop:
					return
				case <-time.After(time.Millisecond):
				}
			}
		})
	}
	t.Cleanup(func() { close(stop); wg.Wait() })
	return &n
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("not reached: " + what)
		}
	}
}

// SMS wait while the SMSC is nearly congested, and go on when it is not.
func TestSendGateFollowsTheLoad(t *testing.T) {
	l := &loadedSMSC{conns: 1, state: 20}
	var held atomic.Bool
	g := startGate(t, l, false, held.Store)
	n := passes(t, g)
	eventually(t, "SMS go", func() bool { return n.Load() > 50 })
	l.set(func() { l.state = 95; l.last = 95; l.at = time.Now() })
	time.Sleep(20 * time.Millisecond)
	before := n.Load()
	time.Sleep(300 * time.Millisecond)
	if got := n.Load() - before; got != 0 {
		t.Fatalf("%d SMS went to a full SMSC", got)
	}
	if g.Reason() != HeldByLoad {
		t.Errorf("reason %q", g.Reason())
	}
	eventually(t, "the cards wait too", held.Load)
	l.set(func() { l.state = 50 })
	eventually(t, "SMS go again", func() bool { return n.Load() > before+50 })
	eventually(t, "the cards go again", func() bool { return !held.Load() })
}

// Without the signal the cap is the limit, and without a cap nothing goes.
func TestSendGateWithoutASignal(t *testing.T) {
	l := &loadedSMSC{conns: 1, state: -1}
	capped := startGate(t, l, true, nil)
	n := passes(t, capped)
	eventually(t, "SMS go at the cap", func() bool { return n.Load() > 50 })

	var held atomic.Bool
	g := startGate(t, &loadedSMSC{conns: 1, state: -1}, false, held.Store)
	none := passes(t, g)
	eventually(t, "the cards wait", held.Load)
	if g.Reason() != HeldByNoSignal || none.Load() != 0 {
		t.Errorf("reason %q, %d SMS", g.Reason(), none.Load())
	}
	if _, known := g.Signal(); known {
		t.Error("there is no signal")
	}
}

// What was said long ago does not count: nothing goes until the SMSC answers.
func TestSendGateWhenTheSMSCDoesNotAnswer(t *testing.T) {
	l := &loadedSMSC{conns: 1, at: time.Now().Add(-time.Hour), mute: true}
	g := startGate(t, l, true, nil)
	n := passes(t, g)
	time.Sleep(200 * time.Millisecond)
	if n.Load() != 0 {
		t.Fatalf("%d SMS", n.Load())
	}
	l.set(func() { l.mute = false })
	eventually(t, "SMS go", func() bool { return n.Load() > 50 })
}

// A stop ends the wait.
func TestSendGateStops(t *testing.T) {
	g := startGate(t, &loadedSMSC{conns: 1, state: 99}, false, nil)
	stop := make(chan struct{})
	res := make(chan error, 1)
	go func() { res <- g.Wait(stop) }()
	time.Sleep(50 * time.Millisecond)
	close(stop)
	select {
	case err := <-res:
		if err != ErrGateClosed {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("still waiting")
	}
}

// SMS that piled up leave at the cap, not all at once.
func TestWaitWireKeepsTheCap(t *testing.T) {
	th := NewThrottle()
	th.SetCap(100)
	start := time.Now()
	for range 60 {
		if !th.WaitWire(nil) {
			t.Fatal("stopped")
		}
	}
	if d := time.Since(start); d < 400*time.Millisecond {
		t.Fatalf("60 SMS in %v at 100 per second", d)
	}
	stop := make(chan struct{})
	close(stop)
	for range 20 {
		if !th.WaitWire(stop) {
			return
		}
	}
	t.Fatal("does not stop")
}

// What piled up of a campaign leaves at the campaign's rate, and does not hold up
// the others meanwhile.
func TestTakeWireKeepsTheCampaignsRate(t *testing.T) {
	th := NewThrottle()
	th.Set("slow", 50)
	if th.TakeWire("other", 1) != nil {
		t.Fatal("a campaign without a rate waits")
	}
	var wait func(<-chan struct{}) bool
	now := 0
	for range 30 {
		if wait = th.TakeWire("slow", 1); wait == nil {
			now++
		}
	}
	if now > 5 {
		t.Fatalf("%d SMS at once at 50 per second", now)
	}
	start := time.Now()
	if !wait(nil) || time.Since(start) < 400*time.Millisecond {
		t.Fatalf("the 30th SMS left after %v", time.Since(start))
	}
	if th.TakeWire("slow", 100) != nil { // the next one waits for its hundred SMS
		if wait = th.TakeWire("slow", 1); wait == nil {
			t.Fatal("the SMS of a long command do not count")
		}
	}
	stop := make(chan struct{})
	close(stop)
	if wait(stop) {
		t.Fatal("does not stop")
	}
	th.Forget("slow")
	if !wait(nil) {
		t.Fatal("waits for a rate that is gone")
	}
}
