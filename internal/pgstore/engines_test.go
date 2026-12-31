package pgstore

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"ota-platform/internal/cardgroup"
	"ota-platform/internal/cluster"
	"ota-platform/internal/execstate"
	"ota-platform/internal/pipeline"
	"ota-platform/internal/testdb"
)

// peer is an engine that shares the cards: an owner and its state writers. The
// tests call share themselves.
type peer struct {
	t *testing.T
	*Owner
	bus   *pipeline.Bus
	stop  context.CancelFunc
	fatal atomic.Pointer[error]
}

func newPeer(t *testing.T, database *gorm.DB, name string) *peer {
	t.Helper()
	p := &peer{t: t, Owner: NewOwner(database, name, zap.NewNop()),
		bus: pipeline.NewBus(pipeline.BusConfig{MessageLog: 100, MessageWriters: 2, CardStates: 100, StateWriters: 2})}
	ctx, stop := context.WithCancel(context.Background())
	p.stop = stop
	cfg := CardStateWriterConfig{MaxBatch: 100, FlushInterval: time.Hour, FailStop: time.Hour, Engine: p.ID(),
		OnFatal: func(err error) { p.fatal.CompareAndSwap(nil, &err) }}
	for _, ch := range p.bus.CardStates {
		go RunCardStateWriter(ctx, ch, database, cfg, zap.NewNop())
	}
	for _, ch := range p.bus.MessageLog {
		go RunMessageWriter(ctx, ch, database, MessageWriterConfig{MaxBatch: 100, FlushInterval: time.Hour}, zap.NewNop())
	}
	p.Share(Sharing{URL: "http://" + name, Drain: p.bus.Drain})
	if err := p.Start(context.Background(), func(error) {}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stop(); _ = p.GiveUp(context.Background()) })
	return p
}

func onlyPeers(t *testing.T, database *gorm.DB) {
	t.Helper()
	if err := database.Exec(`DELETE FROM engines`).Error; err != nil {
		t.Fatal(err)
	}
}

// settle lets the engines share until nothing changes any more.
func settle(t *testing.T, peers ...*peer) {
	t.Helper()
	for range 6 {
		for _, p := range peers {
			if err := p.share(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
	}
	var seen [cardgroup.Count]int
	for _, p := range peers {
		for _, n := range p.mineNow() {
			seen[n]++
		}
	}
	for n, owners := range seen {
		if owners != 1 {
			t.Fatalf("card group %d has %d engines", n, owners)
		}
	}
}

func (p *peer) store(ev pipeline.CardStateChange) error {
	done := make(chan error, 1)
	ev.Done = done
	p.bus.CardStates.For(ev.CardID) <- ev
	return <-done
}

// Engines share the groups evenly when one joins and when one leaves, and the
// state of a card goes along.
func TestEnginesShareTheGroups(t *testing.T) {
	f := newCardFixture(t)
	onlyPeers(t, f.db)
	var cards []string
	for range 60 {
		cards = append(cards, f.card())
	}
	camp := startedCampaign(t, f.db, cards...)
	a := newPeer(t, f.db, "a")
	if n := len(a.mineNow()); n != cardgroup.Count || a.Part() != 1 {
		t.Fatalf("alone: %d groups, part %v", n, a.Part())
	}
	// Half of the cards wait for an answer. That is only in memory and in the
	// writer's queue when the groups move: Drain has to store it.
	waiting := map[string]string{}
	for _, card := range cards[:30] {
		f.set(a.Owner, camp, card, "awaiting_dlr")
		st, _ := a.GetCardState(context.Background(), camp, card)
		ev := stateChange(camp, card, st.TransitionSeq)
		ev.LastMsgID = st.LastMsgID
		waiting[card] = st.LastMsgID
		a.bus.CardStates.For(card) <- ev
	}

	b, c := newPeer(t, f.db, "b"), newPeer(t, f.db, "c")
	settle(t, a, b, c)
	for _, p := range []*peer{a, b, c} {
		if n := len(p.mineNow()); n < 84 || n > 86 {
			t.Fatalf("%s has %d groups", p.name, n)
		}
	}
	check := func(peers ...*peer) {
		t.Helper()
		todo := map[string]bool{}
		for _, p := range peers {
			for card := range f.take(p.Owner, camp) {
				if todo[card] || !p.Mine(card) {
					t.Fatalf("card %s is given to the planner twice or by the wrong engine", card)
				}
				todo[card] = true
			}
			for card, msg := range waiting {
				st, _ := p.GetCardState(context.Background(), camp, card)
				if p.Mine(card) && (st == nil || st.Status != "awaiting_dlr" || st.LastMsgID != msg) {
					t.Fatalf("%s knows the card as %+v", p.name, st)
				}
				if e := p.Elsewhere(card); (e == nil) != p.Mine(card) {
					t.Fatalf("%s: mine %v, elsewhere %+v", p.name, p.Mine(card), e)
				}
			}
		}
		if len(todo) != 30 {
			t.Fatalf("%d cards to send, want 30", len(todo))
		}
	}
	check(a, b, c)

	// One stops, one is killed: its claim runs out.
	b.stop()
	if err := b.GiveUp(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, p := range []*peer{a, c} {
		for _, camp := range p.campaigns() {
			camp.planAgain()
		}
	}
	settle(t, a, c)
	check(a, c)
	a.stop()
	a.stopRenewing()
	f.exec(`UPDATE engines SET expires_at = now() - INTERVAL '1 second' WHERE id = ?`, a.ID())
	for _, camp := range c.campaigns() {
		camp.planAgain()
	}
	settle(t, c)
	check(c)
	if err := a.share(context.Background()); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("the engine without a claim goes on: %v", err)
	}
}

// Two engines that are both alive: from the moment a group is given away, the
// old one can store nothing for its cards, whatever it still has in hand, and
// what it is just storing holds up the change.
func TestFenceBetweenLivingEngines(t *testing.T) {
	f := newCardFixture(t)
	onlyPeers(t, f.db)
	ctx := context.Background()
	cards := make([]string, 40)
	for i := range cards {
		cards[i] = f.card()
	}
	camp := startedCampaign(t, f.db, cards...)
	a := newPeer(t, f.db, "a")

	// Transactions of the first engine under way for every card.
	tx := f.db.Begin()
	defer tx.Rollback()
	for _, card := range cards {
		if err := a.Fence(tx, card); err != nil {
			t.Fatal(err)
		}
	}
	b := newPeer(t, f.db, "b")
	moved := make(chan error, 1)
	go func() { moved <- a.share(ctx) }()
	select {
	case err := <-moved:
		t.Fatalf("groups were given up during a transaction: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := b.share(ctx); err != nil || len(b.mineNow()) != 0 {
		t.Fatalf("the second engine took groups too early: %d, %v", len(b.mineNow()), err)
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if err := <-moved; err != nil {
		t.Fatal(err)
	}
	settle(t, a, b)

	// The old engine tries all the same, as if its own bookkeeping were wrong.
	var kept, gone string
	for _, card := range cards {
		if a.Mine(card) {
			kept = card
		} else {
			gone = card
		}
	}
	if err := a.store(stateChange(camp, kept, 1)); err != nil {
		t.Fatalf("a card it kept: %v", err)
	}
	if err := f.db.Transaction(func(tx *gorm.DB) error { return a.Fence(tx, gone) }); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("fence for a card that moved: %v", err)
	}
	if err := b.store(stateChange(camp, gone, 1)); err != nil {
		t.Fatalf("the new owner: %v", err)
	}
	if err := a.store(stateChange(camp, gone, 2)); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("a card that moved: %v", err)
	}
	if a.fatal.Load() == nil {
		t.Fatal("the old engine goes on after it tried to store for another one's card")
	}
	if n := storedRows(t, f.db, camp); n != int64(len(cards))+2 {
		t.Fatalf("%d rows", n)
	}
}

// An engine finishes the card it has in hand before it gives up the group, and
// one that froze half way through giving up is refused when it wakes.
func TestGivingUpWaitsForTheWorkInHand(t *testing.T) {
	f := newCardFixture(t)
	onlyPeers(t, f.db)
	ctx := context.Background()
	a := newPeer(t, f.db, "a")
	card := ""
	for card == "" || cardgroup.Of(uuid.MustParse(card)) < 200 { // the last groups go first
		card = uuid.NewString()
	}
	leave, ok := a.Enter(card)
	if !ok {
		t.Fatal("not mine")
	}
	b := newPeer(t, f.db, "b")
	moved := make(chan error, 1)
	go func() { moved <- a.share(ctx) }()
	select {
	case <-moved:
		t.Fatal("the group was given up with a card in hand")
	case <-time.After(200 * time.Millisecond):
	}

	// It stays frozen until its claim has run out and the other has its cards.
	a.stopRenewing()
	f.exec(`UPDATE engines SET expires_at = now() - INTERVAL '1 second' WHERE id = ?`, a.ID())
	settle(t, b)
	leave()
	if err := <-moved; !errors.Is(err, ErrNotOwner) {
		t.Fatalf("the engine that woke up: %v", err)
	}
	if n := len(b.mineNow()); n != cardgroup.Count {
		t.Fatalf("the other engine has %d groups", n)
	}
}

// Keys and counters are cached for the planner's cards only while the engine
// has them: it does not give up a group in between.
func TestGivingUpWaitsForThePlanner(t *testing.T) {
	database := testdb.DB(t)
	onlyPeers(t, database)
	a := newPeer(t, database, "a")
	var cards []pipeline.CardEvent
	for range 1000 {
		cards = append(cards, pipeline.CardEvent{CardID: uuid.NewString()})
	}
	mine, leave := a.EnterAll(cards)
	if len(mine) != len(cards) {
		t.Fatalf("%d of %d cards", len(mine), len(cards))
	}
	newPeer(t, database, "b")
	moved := make(chan error, 1)
	go func() { moved <- a.share(context.Background()) }()
	select {
	case <-moved:
		t.Fatal("groups were given up while their cards were being prepared")
	case <-time.After(200 * time.Millisecond):
	}
	leave()
	if err := <-moved; err != nil {
		t.Fatal(err)
	}
	mine, leave = a.EnterAll(cards)
	leave()
	if len(mine) == 0 || len(mine) > len(cards)*2/3 {
		t.Fatalf("after giving up half of the groups it has %d of %d cards", len(mine), len(cards))
	}
}

// Planners of several campaigns and an engine that shares do not wait for each
// other for ever.
func TestPlannersWhileGroupsClose(t *testing.T) {
	a := NewOwner(nil, "a", zap.NewNop())
	var all []int16
	for n := range int16(cardgroup.Count) {
		all = append(all, n)
	}
	a.setMine(all, true)
	done := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 300 {
				var cards []pipeline.CardEvent
				for range 300 {
					cards = append(cards, pipeline.CardEvent{CardID: uuid.NewString()})
				}
				_, leave := a.EnterAll(cards)
				leave()
			}
		}()
	}
	go func() { wg.Wait(); close(done) }()
	for deadline := time.After(30 * time.Second); ; {
		a.setMine(all, false)
		a.setMine(all, true)
		select {
		case <-done:
			return
		case <-deadline:
			t.Fatal("they wait for each other")
		default:
		}
	}
}

// A group that becomes busy while it is being closed stays.
func TestGroupThatBecomesBusyStays(t *testing.T) {
	database := testdb.DB(t)
	onlyPeers(t, database)
	a := newPeer(t, database, "a")
	asked := 0
	a.sharing.Busy = func() map[int16]bool {
		if asked++; asked == 1 {
			return nil // when the groups are chosen
		}
		return map[int16]bool{255: true} // after they are closed
	}
	newPeer(t, database, "b")
	if err := a.share(context.Background()); err != nil {
		t.Fatal(err)
	}
	mine := a.mineNow()
	if len(mine) != 129 || mine[128] != 255 {
		t.Fatalf("groups %v", mine)
	}
}

// Without a URL an engine shares with nobody.
func TestEngineWithoutURLWaits(t *testing.T) {
	database := testdb.DB(t)
	onlyPeers(t, database)
	newPeer(t, database, "a")
	alone := NewOwner(database, "alone", zap.NewNop())
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := alone.Start(ctx, func(error) {}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("started beside another engine: %v", err)
	}
}

// An engine that cannot send leaves its cards to those that can. If none can,
// nothing moves.
func TestEngineThatCannotSend(t *testing.T) {
	database := testdb.DB(t)
	onlyPeers(t, database)
	a, b := newPeer(t, database, "a"), newPeer(t, database, "b")
	settle(t, a, b)
	ready := func(p *peer, ready bool) {
		if err := database.Exec(`UPDATE engines SET ready = ? WHERE id = ?`, ready, p.ID()).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, step := range []struct {
		a, b bool
		want int // groups of a
	}{{true, false, 256}, {false, false, 128}, {false, true, 0}, {true, true, 128}} {
		ready(a, step.a)
		ready(b, step.b)
		settle(t, a, b)
		if n := len(a.mineNow()); n != step.want {
			t.Fatalf("ready %v %v: %d groups, want %d", step.a, step.b, n, step.want)
		}
	}
}

// Many cards are worked on while engines come and go. Every change of a card
// builds on the one before, whichever engine made it: none is lost and none is
// made twice.
func TestCardsKeepTheirHistoryWhileGroupsMove(t *testing.T) {
	f := newCardFixture(t)
	onlyPeers(t, f.db)
	ctx := context.Background()
	cards := make([]string, 200)
	for i := range cards {
		cards[i] = f.card()
	}
	camp := startedCampaign(t, f.db, cards...)
	peers := []*peer{newPeer(t, f.db, "a"), newPeer(t, f.db, "b"), newPeer(t, f.db, "c")}

	var changes [200]atomic.Int64
	var locks [200]sync.Mutex // the executor's lock per card, in each engine; here one for all is not enough to hide anything: the state comes from the engine
	stop := make(chan struct{})
	var work sync.WaitGroup
	for range 24 {
		work.Add(1)
		go func() {
			defer work.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				i, p := rand.IntN(len(cards)), peers[rand.IntN(len(peers))]
				leave, ok := p.Enter(cards[i])
				if !ok {
					continue
				}
				locks[i].Lock()
				st, err := p.GetCardState(ctx, camp, cards[i])
				if err == nil && st == nil {
					err = fmt.Errorf("the owner does not know card %s", cards[i])
				}
				if err == nil {
					next := execstate.CardState{CampaignID: camp, Status: "awaiting_dlr", CurrentStep: 1, TransitionSeq: st.TransitionSeq + 1}
					ev := stateChange(camp, cards[i], next.TransitionSeq)
					ev.Was = st.Status
					if rand.IntN(2) == 0 { // some wait for the commit, some only go to the writer
						err = p.store(ev)
					} else {
						p.bus.CardStates.For(cards[i]) <- ev
					}
					if err == nil {
						err = p.SetCardState(ctx, camp, cards[i], &next)
						changes[i].Add(1)
					}
				}
				locks[i].Unlock()
				leave()
				if err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	for n := range 12 {
		// Every time another engine cannot send, so groups keep moving.
		for i, p := range peers {
			f.exec(`UPDATE engines SET ready = ? WHERE id = ?`, i != n%3, p.ID())
		}
		for range 4 {
			for _, p := range peers {
				if err := p.share(ctx); err != nil {
					t.Fatal(err)
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	close(stop)
	work.Wait()
	total := int64(0)
	for _, p := range peers {
		if err := p.bus.Drain(ctx); err != nil {
			t.Fatal(err)
		}
		if err := p.fatal.Load(); err != nil {
			t.Fatalf("%s: %v", p.name, *err)
		}
	}
	for i, card := range cards {
		var last int64
		if err := f.db.Raw(`SELECT max(transition_seq) FROM card_states WHERE campaign_id = ? AND card_id = ?`, camp, card).Scan(&last).Error; err != nil {
			t.Fatal(err)
		}
		if n := changes[i].Load(); last != n {
			t.Errorf("card %s: %d changes, the last one stored is %d", card, n, last)
		}
		total += changes[i].Load()
	}
	var counted int64
	f.db.Raw(`SELECT in_progress FROM campaign_stats WHERE campaign_id = ?`, camp).Scan(&counted)
	t.Logf("%d changes, totals %d in progress", total, counted)
	touched := int64(0)
	for i := range cards {
		if changes[i].Load() > 0 {
			touched++
		}
	}
	if counted != touched {
		t.Errorf("totals say %d cards in progress, want %d", counted, touched)
	}
}

// Too few connections for one more engine: it says so and does not start.
func TestNotEnoughConnections(t *testing.T) {
	database := testdb.DB(t)
	o := NewOwner(database, "greedy", zap.NewNop())
	o.Share(Sharing{Connections: 1 << 20})
	err := o.Start(context.Background(), func(error) {})
	if err == nil || !strings.Contains(err.Error(), "max_connections") {
		t.Fatalf("start: %v", err)
	}
}

// The claim of an engine that has just died does not keep a new one from
// starting.
func TestEngineStartsAfterOneDied(t *testing.T) {
	database := testdb.DB(t)
	onlyPeers(t, database)
	newPeer(t, database, "a")
	b := NewOwner(database, "b", zap.NewNop())
	asked := 0
	b.Share(Sharing{URL: "http://b", Check: func(context.Context, []cluster.Engine) error {
		if asked++; asked == 1 {
			return errors.New("connection refused")
		}
		return nil
	}})
	if err := b.Start(context.Background(), func(error) {}); err != nil || asked != 2 {
		t.Fatalf("asked %d times: %v", asked, err)
	}
	if err := b.GiveUp(context.Background()); err != nil {
		t.Fatal(err)
	}
}
