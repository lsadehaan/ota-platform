package pgstore

import (
	"context"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"ota-platform/internal/cardgroup"
	"ota-platform/internal/execstate"
	"ota-platform/internal/executor"
	"ota-platform/internal/pipeline"
	"ota-platform/internal/testdb"
)

func TestMain(m *testing.M) { os.Exit(testdb.Main(m)) }

// The owner tests create their own rows (random ids) and remove them afterwards.

type cardFixture struct {
	t       *testing.T
	db      *gorm.DB
	profile string
	cards   []string
	camps   []string
	seq     map[string]int
}

func newCardFixture(t *testing.T) *cardFixture {
	f := &cardFixture{t: t, db: testdb.DB(t), profile: uuid.NewString(), seq: map[string]int{}}
	f.exec(`INSERT INTO profiles (id, name) VALUES (?, ?)`, f.profile, "owner-test-"+f.profile[:8])
	t.Cleanup(func() {
		for _, c := range f.camps {
			f.db.Exec(`DELETE FROM card_states WHERE campaign_id = ?`, c)
			f.db.Exec(`DELETE FROM campaigns WHERE id = ?`, c)
		}
		for _, c := range f.cards {
			f.db.Exec(`DELETE FROM cards WHERE id = ?`, c)
		}
		f.db.Exec(`DELETE FROM profiles WHERE id = ?`, f.profile)
	})
	return f
}

func (f *cardFixture) exec(sql string, args ...interface{}) {
	f.t.Helper()
	if err := f.db.Exec(sql, args...).Error; err != nil {
		f.t.Fatal(err)
	}
}

func (f *cardFixture) card() string {
	id := uuid.NewString()
	f.exec(`INSERT INTO cards (id, iccid, imsi, msisdn, profile_id) VALUES (?, ?, ?, ?, ?)`,
		id, "test-"+id[:8], "001010000000000", "test-"+id[:8], f.profile)
	f.cards = append(f.cards, id)
	return id
}

func (f *cardFixture) campaign(status string, started time.Time) string {
	id := uuid.NewString()
	f.exec(`INSERT INTO campaigns (id, name, status, started_at) VALUES (?, ?, ?, ?)`, id, "owner-test", status, started)
	f.camps = append(f.camps, id)
	return id
}

func (f *cardFixture) state(campaign, card, status string, age time.Duration) {
	k := campaign + card
	f.seq[k]++
	var msg interface{}
	if status == "awaiting_dlr" || status == "awaiting_por" {
		msg = uuid.NewString()
	}
	f.exec(`INSERT INTO card_states (card_group, card_id, campaign_id, status, current_step, retry_count, last_msg_id, transition_seq, updated_at)
		VALUES (card_group(?), ?, ?, ?, 1, 0, ?, ?, ?)`, card, card, campaign, status, msg, f.seq[k], time.Now().Add(-age))
}

func (f *cardFixture) setStatus(campaign, status string) {
	f.exec(`UPDATE campaigns SET status = ? WHERE id = ?`, status, campaign)
}

// testEngine registers an engine that may store states, until an owner starts.
func testEngine(t *testing.T, database *gorm.DB) uuid.UUID {
	t.Helper()
	id := uuid.MustParse("00000000-0000-7000-8000-00000000e001")
	if err := database.Exec(`INSERT INTO engines (id, name, expires_at, groups) VALUES (?, 'test', now(), ARRAY(SELECT generate_series(0, 255))) ON CONFLICT DO NOTHING`, id).Error; err != nil {
		t.Fatal(err)
	}
	return id
}

// startOwner takes the cards from any engine of an earlier test, as after its
// claim expired, and loads the campaigns.
func startOwner(t *testing.T, database *gorm.DB) *Owner {
	t.Helper()
	if err := database.Exec(`UPDATE engines SET expires_at = now() - INTERVAL '1 second'`).Error; err != nil {
		t.Fatal(err)
	}
	o := NewOwner(database, "test", zap.NewNop())
	if err := o.Start(context.Background(), func(error) {}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = o.GiveUp(context.Background()) })
	return o
}

func (f *cardFixture) refresh(o *Owner) {
	f.t.Helper()
	if err := o.refresh(context.Background(), true); err != nil {
		f.t.Fatal(err)
	}
}

// set is what the executor does with a new state.
func (f *cardFixture) set(o *Owner, campaign, card, status string) {
	f.t.Helper()
	ctx := context.Background()
	st := execstate.CardState{CampaignID: campaign, CurrentStep: 1}
	if prev, err := o.GetCardState(ctx, campaign, card); err != nil {
		f.t.Fatal(err)
	} else if prev != nil {
		st = *prev
	}
	st.Status, st.LastMsgID = status, uuid.NewString()
	st.TransitionSeq++
	if err := o.SetCardState(ctx, campaign, card, &st); err != nil {
		f.t.Fatal(err)
	}
}

func (f *cardFixture) acquire(o *Owner, card, campaign string) (bool, string) {
	f.t.Helper()
	ok, holder, err := o.Acquire(context.Background(), card, campaign)
	if err != nil {
		f.t.Fatal(err)
	}
	return ok, holder
}

func (f *cardFixture) nextQueued(o *Owner, card string) string {
	f.t.Helper()
	q, err := o.NextQueued(context.Background(), card)
	if err != nil {
		f.t.Fatal(err)
	}
	if q == nil {
		return ""
	}
	return q.CampaignID
}

func (f *cardFixture) ready(o *Owner, card string) bool {
	f.t.Helper()
	rows, err := o.ReadyQueued(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	return slices.ContainsFunc(rows, func(r executor.QueuedCard) bool { return r.CardID == card })
}

// A card works for one campaign at a time, the first that started goes first,
// and the next one follows when it has ended.
func TestOneCampaignPerCard(t *testing.T) {
	f := newCardFixture(t)
	ctx := context.Background()
	card := f.card()
	a := f.campaign("running", time.Now().Add(-2*time.Minute))
	b := f.campaign("running", time.Now().Add(-time.Minute))
	f.state(a, card, "pending", 0)
	f.state(b, card, "pending", 0)
	o := startOwner(t, f.db)

	if ok, holder := f.acquire(o, card, b); ok || holder != a {
		t.Fatalf("B took the card before A: ok=%v holder=%s", ok, holder)
	}
	if ok, _ := f.acquire(o, card, a); !ok {
		t.Fatal("A could not take the card")
	}
	f.set(o, a, card, "awaiting_dlr")
	if ok, holder := f.acquire(o, card, b); ok || holder != a {
		t.Fatalf("B while A waits: ok=%v holder=%s", ok, holder)
	}
	if ok, _ := f.acquire(o, card, a); !ok {
		t.Fatal("A could not send again")
	}
	if active, _ := o.ActiveCampaign(ctx, card); active != a {
		t.Fatalf("active campaign %q", active)
	}
	f.set(o, b, card, "queued")
	if f.nextQueued(o, card) != b || f.ready(o, card) {
		t.Fatal("B must be queued and not ready")
	}
	f.set(o, a, card, "completed")
	if err := o.Release(ctx, card, a); err != nil {
		t.Fatal(err)
	}
	if !f.ready(o, card) {
		t.Fatal("B is not ready after A")
	}
	if ok, _ := f.acquire(o, card, b); !ok {
		t.Fatal("B could not take the free card")
	}
}

// A paused campaign keeps a card that still owes it an answer, and gives way
// between two messages. An aborted one keeps nothing.
func TestPausedAndAbortedCampaignsGiveWay(t *testing.T) {
	f := newCardFixture(t)
	waiting, between := f.card(), f.card()
	a := f.campaign("running", time.Now().Add(-2*time.Minute))
	b := f.campaign("running", time.Now().Add(-time.Minute))
	for _, c := range []string{waiting, between} {
		f.state(a, c, "pending", 0)
		f.state(b, c, "pending", 0)
	}
	o := startOwner(t, f.db)
	for _, c := range []string{waiting, between} {
		if ok, _ := f.acquire(o, c, a); !ok {
			t.Fatal("A acquire")
		}
	}
	f.set(o, a, waiting, "awaiting_por")
	f.set(o, a, between, "pending")
	if ok, holder := f.acquire(o, between, b); ok || holder != a {
		t.Fatalf("B between two messages of A: %v %s", ok, holder)
	}
	f.setStatus(a, "paused")
	f.refresh(o)
	if ok, _ := f.acquire(o, waiting, b); ok {
		t.Fatal("B took the card while A waits for its answer")
	}
	if ok, _ := f.acquire(o, between, b); !ok {
		t.Fatal("B did not get the card of the paused campaign")
	}
	f.set(o, b, between, "awaiting_dlr")
	f.setStatus(a, "running")
	f.refresh(o)
	if ok, holder := f.acquire(o, between, a); ok || holder != b {
		t.Fatalf("A resumed while B waits: %v %s", ok, holder)
	}
	f.set(o, b, waiting, "queued")
	f.setStatus(a, "aborted")
	f.refresh(o)
	if !f.ready(o, waiting) {
		t.Fatal("the card of the aborted campaign is not ready")
	}
	if ok, _ := f.acquire(o, waiting, b); !ok {
		t.Fatal("B did not get the card of the aborted campaign")
	}
}

// After a restart a card stays with the campaign that was between two commands
// to it, also when an earlier one that had given way runs again.
func TestRestartKeepsTheBusyCampaign(t *testing.T) {
	f := newCardFixture(t)
	card := f.card()
	a := f.campaign("running", time.Now().Add(-10*time.Minute))
	b := f.campaign("running", time.Now().Add(-9*time.Minute))
	f.state(a, card, "pending", 5*time.Minute)
	f.state(b, card, "pending", time.Minute)
	f.exec(`UPDATE card_states SET current_step = 2 WHERE card_id = ?`, card)
	o := startOwner(t, f.db)
	if ok, holder := f.acquire(o, card, a); ok || holder != b {
		t.Fatalf("A came between two commands of B: %v %s", ok, holder)
	}
	if ok, _ := f.acquire(o, card, b); !ok {
		t.Fatal("B could not go on")
	}
}

// Campaigns wait for the loading of one that started before them.
func TestLaterCampaignWaitsForLoad(t *testing.T) {
	f := newCardFixture(t)
	card := f.card()
	a := f.campaign("running", time.Now().Add(-2*time.Minute))
	b := f.campaign("running", time.Now().Add(-time.Minute))
	f.state(a, card, "pending", 0)
	f.state(b, card, "pending", 0)
	o := startOwner(t, f.db)
	c := o.campaign(a)
	loaded := c.cards
	c.cards = nil
	if run := o.Runnable(); len(run) != 0 {
		t.Fatalf("runnable while A loads: %+v", run)
	}
	c.cards = loaded
	if run := o.Runnable(); len(run) != 2 {
		t.Fatalf("runnable: %+v", run)
	}
}

func TestOverdue(t *testing.T) {
	f := newCardFixture(t)
	c1, c2, c3 := f.card(), f.card(), f.card()
	a := f.campaign("running", time.Now().Add(-10*time.Minute))
	f.state(a, c1, "awaiting_dlr", 5*time.Minute)  // overdue
	f.state(a, c2, "awaiting_por", 10*time.Second) // not yet
	f.state(a, c3, "pending", 5*time.Minute)       // not waiting
	rows, err := startOwner(t, f.db).Overdue(context.Background(), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].CardID != c1 || rows[0].CampaignID != a || rows[0].MsgID == "" || rows[0].Status != "awaiting_dlr" {
		t.Fatalf("overdue %+v, want %s", rows, c1)
	}
}

func (f *cardFixture) take(o *Owner, campaign string) map[string]pipeline.CardEvent {
	out := map[string]pipeline.CardEvent{}
	for {
		evs := o.TakeCards(campaign, 2)
		if len(evs) == 0 {
			return out
		}
		for _, ev := range evs {
			if _, twice := out[ev.CardID]; twice {
				f.t.Errorf("card %s given twice", ev.CardID)
			}
			out[ev.CardID] = ev
		}
	}
}

// The planner gets each card that has to be sent once; after a pause those
// that still have to; after a retry the new ones; after a restart what the
// database says.
func TestPlannerCards(t *testing.T) {
	f := newCardFixture(t)
	ctx := context.Background()
	camp := f.campaign("running", time.Now().Add(-time.Minute))
	cards := []string{f.card(), f.card(), f.card(), f.card(), f.card()}
	for _, c := range cards {
		f.state(camp, c, "pending", 0)
	}
	testdb.Totals(t, f.db, camp)
	f.exec(`UPDATE card_states SET transition_seq = 0 WHERE campaign_id = ?`, camp)
	o := startOwner(t, f.db)
	if run := o.Runnable(); len(run) != 1 || run[0].ID != camp {
		t.Fatalf("runnable %+v", run)
	}
	if got := f.take(o, camp); len(got) != 5 || got[cards[0]].Step != 1 {
		t.Fatalf("cards %+v", got)
	}
	if len(o.Runnable()) != 0 {
		t.Fatal("runnable without cards")
	}
	store := func(card, was, status string) {
		t.Helper()
		f.set(o, camp, card, status)
		st, _ := o.GetCardState(ctx, camp, card)
		if _, err := writeCardStateBatch(ctx, f.db, o.ID(), []pipeline.CardStateChange{{CampaignID: camp, CardID: card, Status: status, Was: was,
			CurrentStep: st.CurrentStep, TransitionSeq: st.TransitionSeq, Timestamp: time.Now()}}, zap.NewNop()); err != nil {
			t.Fatal(err)
		}
	}
	store(cards[0], "pending", "awaiting_dlr")
	store(cards[1], "pending", "failed")
	o.EvictCardState(camp, cards[1])
	store(cards[2], "pending", "pending") // between two messages

	f.setStatus(camp, "paused")
	f.refresh(o)
	if got := f.take(o, camp); len(got) != 0 {
		t.Fatalf("cards of a paused campaign: %v", got)
	}
	f.setStatus(camp, "running")
	f.refresh(o)
	if got := f.take(o, camp); len(got) != 3 || got[cards[0]].CardID != "" || got[cards[1]].CardID != "" {
		t.Fatalf("after the pause: %v", got)
	}

	if reset, err := NewQueryStore(f.db).ResetFailedCards(ctx, nil, uuid.MustParse(camp), 1, time.Now()); err != nil || len(reset) != 1 {
		t.Fatalf("reset %v %v", reset, err)
	}
	f.exec(`UPDATE campaigns SET work_rev = work_rev + 1 WHERE id = ?`, camp)
	f.refresh(o)
	if got := f.take(o, camp); len(got) != 1 || got[cards[1]].CardID == "" {
		t.Fatalf("after the retry: %v", got)
	}
	if st, _ := o.GetCardState(ctx, camp, cards[0]); st == nil || st.Status != "awaiting_dlr" {
		t.Fatalf("the reload changed a waiting card: %+v", st)
	}

	if got := f.take(startOwner(t, f.db), camp); len(got) != 4 || got[cards[0]].CardID != "" {
		t.Fatalf("after a restart: %v", got)
	}
}

// A card that ends while the campaign is loaded again is not brought back by
// what was read before its end.
func TestLoadDoesNotReviveCards(t *testing.T) {
	f := newCardFixture(t)
	ctx := context.Background()
	card := f.card()
	camp := f.campaign("running", time.Now().Add(-time.Minute))
	f.state(camp, card, "awaiting_por", time.Second)
	o := startOwner(t, f.db)
	c := o.campaign(camp)
	c.mu.Lock()
	c.loading = true
	c.mu.Unlock()
	f.set(o, camp, card, "completed")
	o.EvictCardState(camp, card) // the row in the database is still the old one
	if err := o.load(ctx, c, 1); err != nil {
		t.Fatal(err)
	}
	if rows, _ := o.Overdue(ctx, 0); len(rows) != 0 {
		t.Fatalf("the ended card waits again: %+v", rows)
	}
	if w := o.Work(); len(w) != 1 || len(w[0].Cards) != 0 {
		t.Fatalf("still in memory: %+v", w)
	}
}

// While an engine has a live claim no other one starts. When the claim has
// expired it is taken, and then the first engine can store nothing: a send
// whose state is not stored does not go out.
func TestSecondEngineWaitsAndFirstIsFenced(t *testing.T) {
	database := testdb.DB(t)
	ctx := context.Background()
	card := uuid.NewString()
	camp := startedCampaign(t, database, card)
	first := startOwner(t, database)

	second := NewOwner(database, "second", zap.NewNop())
	soon, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	if err := second.Start(soon, func(error) {}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a second engine started: %v", err)
	}

	// A statement of the first engine under way holds up the takeover.
	tx := database.Begin()
	defer tx.Rollback()
	if err := first.Fence(tx, card); err != nil {
		t.Fatal(err)
	}
	if err := database.Exec(`UPDATE engines SET expires_at = now() - INTERVAL '1 second'`).Error; err != nil {
		t.Fatalf("the renewal waits for a fenced transaction: %v", err)
	}
	started := make(chan error, 1)
	go func() { started <- second.Start(ctx, func(error) {}) }()
	select {
	case err := <-started:
		t.Fatalf("the takeover did not wait: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if err := <-started; err != nil {
		t.Fatal(err)
	}
	defer func() { _ = second.GiveUp(ctx) }()

	if err := database.Transaction(func(tx *gorm.DB) error { return first.Fence(tx, card) }); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("fence of the first engine: %v", err)
	}
	states := make(chan pipeline.CardStateChange, 1)
	fatal := make(chan error, 1)
	writer, stop := context.WithCancel(ctx)
	defer stop()
	go RunCardStateWriter(writer, states, database, CardStateWriterConfig{MaxBatch: 10, FlushInterval: time.Hour, FailStop: time.Hour,
		Engine: first.ID(), OnFatal: func(err error) { fatal <- err }}, zap.NewNop())
	ev := stateChange(camp, card, 1)
	done := make(chan error, 1)
	ev.Done = done
	states <- ev
	if err := <-done; !errors.Is(err, ErrNotOwner) {
		t.Fatalf("the send of the first engine: %v", err)
	}
	if err := <-fatal; !errors.Is(err, ErrNotOwner) {
		t.Fatalf("the first engine must stop: %v", err)
	}
	if n := storedRows(t, database, camp); n != 1 {
		t.Fatalf("%d rows, want only the first", n)
	}
	if n := len(second.mineNow()); n != cardgroup.Count {
		t.Fatalf("the second engine has %d groups", n)
	}
}
