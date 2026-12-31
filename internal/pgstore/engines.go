package pgstore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"ota-platform/internal/cardgroup"
	"ota-platform/internal/cluster"
	"ota-platform/internal/pipeline"
)

// How the engines share the cards.
//
// Every engine has a row in engines with the card groups it owns. It keeps the
// row alive; the others remove a row that was not renewed for claimLife. Twice
// a second an engine compares its groups with its share, all groups divided by
// the engines: with too many it gives some up, with too few it takes free
// ones. Nothing is negotiated.
//
// Giving up a group: the engine takes no more work for its cards, finishes
// what it has in hand, waits until all it stored for them is committed, and
// only then takes the group out of its row. The engine that puts it into its
// own row reads the cards after that, so it sees all that happened.
//
// None of this has to be right for a card to be safe: every statement that
// stores states checks the row (see storeStates), and nothing is sent that was
// not stored.

const (
	claimLife  = 15 * time.Second
	claimRenew = 3 * time.Second
	shareEvery = 500 * time.Millisecond
	// engineLock is the advisory lock for taking groups.
	engineLock = 74_212
)

// ErrNotOwner: this engine no longer owns the cards, another one can.
var ErrNotOwner = errors.New("this engine no longer owns its cards")

// Sharing is what an engine needs to share the cards with others.
type Sharing struct {
	// URL is where the other engines reach this one. Without it the engine
	// works alone: it starts when no other engine runs, and others wait for it.
	URL string
	// Check, if set, is asked before the engine joins the others.
	Check func(ctx context.Context, others []cluster.Engine) error
	// Connections is how many connections to Postgres the engine opens at most.
	Connections int
	// Drain returns once everything stored so far is committed.
	Drain func(ctx context.Context) error
	// Busy, if set, names the groups that cannot be given up now.
	Busy func() map[int16]bool
	// Forget drops what else is in memory of the groups' cards.
	Forget func(group func(cardID string) bool)
	// Part, if set, is called when the engine's part of the cards changes.
	Part func(part float64)
}

// Share sets how the engine shares its cards. Call it before Start.
func (o *Owner) Share(s Sharing) { o.sharing = s }

// groupGate lets the handlers of a group's cards in while the engine owns it.
type groupGate struct {
	mu   sync.RWMutex // held for reading while a card is worked on
	mine bool
}

func groupOf(cardID string) (int16, bool) {
	id, err := uuid.Parse(cardID)
	return cardgroup.Of(id), err == nil
}

// Enter starts work on a card. It returns false if this engine does not own
// it; else it owns the card until leave is called.
func (o *Owner) Enter(cardID string) (leave func(), ok bool) {
	n, ok := groupOf(cardID)
	if !ok {
		return nil, false
	}
	g := &o.gates[n]
	g.mu.RLock()
	if !g.mine {
		g.mu.RUnlock()
		return nil, false
	}
	return g.mu.RUnlock, true
}

// EnterAll is Enter for many cards. It returns those that this engine owns.
func (o *Owner) EnterAll(cards []pipeline.CardEvent) (mine []pipeline.CardEvent, leave func()) {
	// Each group once and in the order of their numbers: a group that is being
	// closed lets nobody in any more, so two callers that hold what the other
	// one waits for would wait for ever.
	var wanted, entered [cardgroup.Count]bool
	for _, ev := range cards {
		if n, ok := groupOf(ev.CardID); ok {
			wanted[n] = true
		}
	}
	for n := range wanted {
		if !wanted[n] {
			continue
		}
		g := &o.gates[n]
		g.mu.RLock()
		if entered[n] = g.mine; !entered[n] {
			g.mu.RUnlock()
		}
	}
	mine = make([]pipeline.CardEvent, 0, len(cards))
	for _, ev := range cards {
		if n, ok := groupOf(ev.CardID); ok && entered[n] {
			mine = append(mine, ev)
		}
	}
	return mine, func() {
		for n, in := range entered {
			if in {
				o.gates[n].mu.RUnlock()
			}
		}
	}
}

// Mine says whether this engine owns the card now.
func (o *Owner) Mine(cardID string) bool {
	leave, ok := o.Enter(cardID)
	if ok {
		leave()
	}
	return ok
}

// Elsewhere returns the engine that owns the card, or nil if it is this one or
// nobody has it at the moment.
func (o *Owner) Elsewhere(cardID string) *cluster.Engine {
	n, ok := groupOf(cardID)
	if !ok {
		return nil
	}
	for _, e := range o.Engines() {
		if e.ID != o.id && slices.Contains(e.Groups, n) {
			return &e
		}
	}
	return nil
}

// Engines returns the running engines, this one included, at most half a
// second old.
func (o *Owner) Engines() []cluster.Engine {
	if l := o.engines.Load(); l != nil {
		return *l
	}
	return nil
}

// Part is the part of all cards that this engine owns, from 0 to 1. The cards
// are spread evenly over the groups, so it is also its part of every rate. The
// parts of all engines never add up to more than 1.
func (o *Owner) Part() float64 { return float64(o.owned.Load()) / cardgroup.Count }

// SetReady says whether the engine can send. While it cannot and others can,
// they take its cards.
func (o *Owner) SetReady(ready bool) { o.unready.Store(!ready) }

func (o *Owner) mineNow() []int16 {
	var out []int16
	for n := range o.gates {
		g := &o.gates[n]
		g.mu.RLock()
		if g.mine {
			out = append(out, int16(n))
		}
		g.mu.RUnlock()
	}
	return out
}

func (o *Owner) setMine(groups []int16, mine bool) {
	// All at once: the work in hand on a card takes as long as a commit, and one
	// group after the other would add that up.
	var wg sync.WaitGroup
	for _, n := range groups {
		wg.Add(1)
		go func() {
			defer wg.Done()
			g := &o.gates[n]
			g.mu.Lock() // waits for the work in hand
			defer g.mu.Unlock()
			if g.mine == mine {
				return
			}
			g.mine = mine
			if mine {
				o.owned.Add(1)
			} else {
				o.owned.Add(-1)
			}
		}()
	}
	wg.Wait()
	if o.sharing.Part != nil {
		o.sharing.Part(o.Part())
	}
}

// Alone says whether this engine owns all cards.
func (o *Owner) Alone() bool { return o.owned.Load() == cardgroup.Count }

// Start registers the engine, takes its share of the cards and loads the
// unfinished campaigns. The claim is renewed until GiveUp; onLost is called
// when it is gone.
func (o *Owner) Start(ctx context.Context, onLost func(error)) error {
	started := time.Now()
	for {
		alone, err := o.register(ctx)
		var silent errSilent
		switch {
		case errors.As(err, &silent) && time.Since(started) < claimLife+5*time.Second:
			o.logger.Warn("an engine with a claim cannot be called: trying again until the claim of an engine that has just died has ended", zap.Error(err))
		case err != nil:
			return fmt.Errorf("register the engine: %w", err)
		case alone != "":
			o.logger.Warn("another engine works on this database and one of the two has no OTA_CLUSTER_URL: waiting until it stops or its claim ends",
				zap.String("engine", alone))
		}
		if err == nil && alone == "" {
			break
		}
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	running, stop := context.WithCancel(context.WithoutCancel(ctx))
	o.stopRenewing, o.onLost = stop, onLost
	go o.renew(running) // now: the loading can take longer than the claim lives
	err := o.share(ctx)
	if err == nil {
		err = o.refresh(ctx, true)
	}
	if err != nil {
		_ = o.GiveUp(context.WithoutCancel(ctx))
	}
	return err
}

func (o *Owner) renew(ctx context.Context) {
	ticker := time.NewTicker(claimRenew)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		once, cancel := context.WithTimeout(ctx, claimLife)
		res := o.db.WithContext(once).Exec(`UPDATE engines SET expires_at = now() + make_interval(secs => ?), ready = ? WHERE id = ?`,
			claimLife.Seconds(), !o.unready.Load(), o.id)
		cancel()
		switch {
		case ctx.Err() != nil:
			return
		case res.Error != nil:
			o.logger.Error("renew the engine's claim", zap.Error(res.Error))
		case res.RowsAffected == 0:
			o.onLost(ErrNotOwner)
			return
		}
	}
}

// errSilent: an engine with a claim could not be called.
type errSilent struct{ error }

// register adds the engine's row, still without groups. If the engine cannot
// run beside another one it returns that one's name.
func (o *Owner) register(ctx context.Context) (string, error) {
	others, err := readEngines(ctx, o.db)
	if err != nil {
		return "", err
	}
	others = slices.DeleteFunc(others, func(e cluster.Engine) bool { return e.Expired })
	if o.sharing.Check != nil && len(others) > 0 && blockedByLoner(o.sharing.URL, others) == "" {
		if err := o.sharing.Check(ctx, others); err != nil {
			return "", errSilent{err}
		}
	}
	if err := o.checkConnections(ctx, len(others)+1); err != nil {
		return "", err
	}
	blocker := ""
	err = o.lockGroups(ctx, func(tx *gorm.DB, others []cluster.Engine) error {
		if blocker = blockedByLoner(o.sharing.URL, others); blocker != "" {
			return nil
		}
		return tx.Exec(`INSERT INTO engines (id, name, url, ready, expires_at) VALUES (?, ?, ?, ?, now() + make_interval(secs => ?))`,
			o.id, o.name, o.sharing.URL, !o.unready.Load(), claimLife.Seconds()).Error
	})
	return blocker, err
}

// checkConnections fails if Postgres does not have enough connections for so
// many engines like this one: they would all stand still under load.
func (o *Owner) checkConnections(ctx context.Context, engines int) error {
	var limit int
	if err := o.db.WithContext(ctx).Raw(`SELECT current_setting('max_connections')::int - current_setting('superuser_reserved_connections')::int`).
		Scan(&limit).Error; err != nil {
		return err
	}
	if need := engines * o.sharing.Connections; need > limit {
		return fmt.Errorf("%d engines with up to %d connections each need %d, Postgres has %d: raise max_connections there, or lower DB_MAX_OPEN_CONNS",
			engines, o.sharing.Connections, need, limit)
	}
	return nil
}

// blockedByLoner names an engine that cannot run beside one with this URL.
func blockedByLoner(url string, others []cluster.Engine) string {
	for _, e := range others {
		if url == "" || e.URL == "" {
			return e.Name
		}
	}
	return ""
}

// lockGroups runs change while no other engine can take groups, with the
// engines that are alive; the rows of the others are gone.
func (o *Owner) lockGroups(ctx context.Context, change func(tx *gorm.DB, engines []cluster.Engine) error) error {
	return o.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// An engine that freezes now must not hold the lock for ever.
		if err := tx.Exec(`SET LOCAL idle_in_transaction_session_timeout = '10s'`).Error; err != nil {
			return err
		}
		if err := tx.Exec(`SELECT pg_advisory_xact_lock(?)`, engineLock).Error; err != nil {
			return err
		}
		// Waits for what an expired engine is just storing. After the commit
		// it stores nothing more, so what is loaded then is all there is.
		if err := tx.Exec(`DELETE FROM engines WHERE expires_at < now()`).Error; err != nil {
			return err
		}
		engines, err := readEngines(ctx, tx)
		if err != nil {
			return err
		}
		return change(tx, engines)
	})
}

func readEngines(ctx context.Context, database *gorm.DB) ([]cluster.Engine, error) {
	rows, err := database.WithContext(ctx).Raw(`
		SELECT id, name, url, started_at, ready, array_to_string(groups, ','), expires_at < now() FROM engines ORDER BY started_at, id`).Rows()
	if err != nil {
		return nil, fmt.Errorf("read the engines: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []cluster.Engine
	for rows.Next() {
		var e cluster.Engine
		var groups string
		if err := rows.Scan(&e.ID, &e.Name, &e.URL, &e.StartedAt, &e.Ready, &groups, &e.Expired); err != nil {
			return nil, err
		}
		for _, s := range strings.FieldsFunc(groups, func(r rune) bool { return r == ',' }) {
			n, err := strconv.ParseInt(s, 10, 16)
			if err != nil || n < 0 || n >= cardgroup.Count {
				return nil, fmt.Errorf("engine %s has card group %q", e.ID, s)
			}
			e.Groups = append(e.Groups, int16(n))
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// pgArray is groups as a Postgres array.
func pgArray(groups []int16) string {
	s := make([]string, len(groups))
	for i, n := range groups {
		s[i] = strconv.Itoa(int(n))
	}
	return "{" + strings.Join(s, ",") + "}"
}

// GiveUp ends the claim. Nothing may be stored any more.
func (o *Owner) GiveUp(ctx context.Context) error {
	o.stopRenewing()
	return o.db.WithContext(ctx).Exec(`DELETE FROM engines WHERE id = ?`, o.id).Error
}

// Fence fails with ErrNotOwner unless the engine owns the card, and keeps the
// card with it until the transaction ends.
func (o *Owner) Fence(tx *gorm.DB, cardID string) error {
	n, ok := groupOf(cardID)
	if !ok {
		return fmt.Errorf("card id %q", cardID)
	}
	// An engine that freezes now must not keep the claim for ever.
	if err := tx.Exec(`SET LOCAL idle_in_transaction_session_timeout = '10s'`).Error; err != nil {
		return err
	}
	var ids []uuid.UUID
	if err := tx.Raw(`SELECT id FROM engines WHERE id = ? AND groups @> ARRAY[?::smallint] FOR KEY SHARE`, o.id, n).Scan(&ids).Error; err != nil {
		return fmt.Errorf("check the engine's claim: %w", err)
	}
	if len(ids) == 0 {
		return ErrNotOwner
	}
	return nil
}

// Run follows the campaigns and shares the cards until ctx ends.
func (o *Owner) Run(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(shareEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			switch err := o.share(ctx); {
			case err == nil || ctx.Err() != nil:
			case errors.Is(err, ErrNotOwner):
				o.onLost(err)
				return
			default:
				o.logger.Error("share the cards with the other engines, trying again", zap.Error(err))
			}
		}
	}()
	ticker := time.NewTicker(campaignsEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-o.poke:
		}
		if err := o.refresh(ctx, false); err != nil && ctx.Err() == nil {
			o.logger.Error("read the running campaigns", zap.Error(err))
		}
	}
}

// Poke makes the owner look at the campaigns now: one was started, paused or
// aborted.
func (o *Owner) Poke() {
	select {
	case o.poke <- struct{}{}:
	default:
	}
}

// share takes the engine to its share of the groups, one step per call and
// each step from what the database says, so that a step that failed is simply
// done again.
func (o *Owner) share(ctx context.Context) error {
	engines, err := readEngines(ctx, o.db)
	if err != nil {
		return err
	}
	alive := slices.DeleteFunc(slices.Clone(engines), func(e cluster.Engine) bool { return e.Expired && e.ID != o.id })
	o.engines.Store(&alive)
	i := slices.IndexFunc(engines, func(e cluster.Engine) bool { return e.ID == o.id })
	if i < 0 {
		return ErrNotOwner
	}
	stored := engines[i].Groups
	share := shareOf(o.id, alive)
	free := cardgroup.Count
	for _, e := range alive {
		free -= len(e.Groups)
	}
	mine := o.mineNow()
	tooMany := o.pick(mine, len(mine)-share)
	tooFew := free > 0 && len(stored) < share
	if len(mine) == len(stored) && len(o.leaving) == 0 && len(tooMany) == 0 && !tooFew {
		return nil
	}

	// The memory changes: not while campaigns are being loaded.
	for tries := 0; !o.loads.TryLock(); tries++ {
		if tries == 20 {
			return nil // a long one: next time
		}
		time.Sleep(10 * time.Millisecond)
	}
	defer o.loads.Unlock()
	if len(tooMany) > 0 {
		// The part is smaller before another engine's gets bigger.
		o.setMine(tooMany, false)
		// What was in hand when the groups closed can have made some busy.
		if stay := o.busy(tooMany); len(stay) > 0 {
			o.setMine(stay, true)
			o.plan()
			tooMany = slices.DeleteFunc(tooMany, func(n int16) bool { return slices.Contains(stay, n) })
		}
		o.leaving = append(o.leaving, tooMany...)
	}
	if len(o.leaving) > 0 {
		if err := o.release(ctx); err != nil {
			return err
		}
		return nil
	}
	if tooFew {
		if stored, err = o.take(ctx); err != nil {
			return err
		}
	}
	return o.adopt(ctx, slices.DeleteFunc(slices.Clone(stored), func(n int16) bool { return slices.Contains(mine, n) }))
}

// shareOf is the number of groups for the engine: all divided by the engines
// that can send, or by all engines if none can.
func shareOf(id uuid.UUID, alive []cluster.Engine) int {
	takers, me := 0, false
	for _, e := range alive {
		if e.Ready {
			takers++
			me = me || e.ID == id
		}
	}
	if takers == 0 {
		takers, me = len(alive), true
	}
	if !me {
		return 0
	}
	return (cardgroup.Count + takers - 1) / takers
}

// pick returns up to n groups that can be given up now, the last ones first.
func (o *Owner) pick(groups []int16, n int) []int16 {
	if n <= 0 {
		return nil
	}
	busy := o.busy(groups)
	var out []int16
	for i := len(groups) - 1; i >= 0 && len(out) < n; i-- {
		if !slices.Contains(busy, groups[i]) {
			out = append(out, groups[i])
		}
	}
	return out
}

// busy returns those of the groups that cannot be given up now.
func (o *Owner) busy(groups []int16) []int16 {
	if o.sharing.Busy == nil {
		return nil
	}
	busy := o.sharing.Busy()
	return slices.DeleteFunc(slices.Clone(groups), func(n int16) bool { return !busy[n] })
}

// plan gives the open cards to the planner again: those that were refused while
// their group was closed or not here.
func (o *Owner) plan() {
	for _, c := range o.campaigns() {
		c.mu.Lock()
		if c.cards != nil {
			c.planAgain()
		}
		c.mu.Unlock()
	}
}

// release gives up the groups in o.leaving, on which no work is done any more.
func (o *Owner) release(ctx context.Context) error {
	started := time.Now()
	if err := o.sharing.Drain(ctx); err != nil {
		return fmt.Errorf("store the last states of card groups before giving them up: %w", err)
	}
	err := o.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// If this engine freezes here, the row must not stay locked: the others
		// remove it when the claim ends.
		if err := tx.Exec(`SET LOCAL idle_in_transaction_session_timeout = '10s'`).Error; err != nil {
			return err
		}
		// FOR UPDATE waits for the statements that store states (FOR KEY
		// SHARE); the update alone would not.
		var ids []uuid.UUID
		if err := tx.Raw(`SELECT id FROM engines WHERE id = ? FOR UPDATE`, o.id).Scan(&ids).Error; err != nil {
			return err
		}
		if len(ids) == 0 {
			return ErrNotOwner
		}
		return tx.Exec(`UPDATE engines SET groups = ARRAY(SELECT unnest(groups) EXCEPT SELECT unnest(?::smallint[])) WHERE id = ?`,
			pgArray(o.leaving), o.id).Error
	})
	if err != nil {
		return err
	}
	o.forget(o.leaving)
	o.logger.Info("card groups given up", zap.Int("groups", len(o.leaving)), zap.Int("left", int(o.owned.Load())), zap.Duration("took", time.Since(started)))
	o.leaving = nil
	return nil
}

// take adds free groups to the engine's row, up to its share, and returns all
// that are in it.
func (o *Owner) take(ctx context.Context) ([]int16, error) {
	var stored []int16
	err := o.lockGroups(ctx, func(tx *gorm.DB, engines []cluster.Engine) error {
		var taken [cardgroup.Count]bool
		me := false
		for _, e := range engines {
			for _, n := range e.Groups {
				if taken[n] {
					return fmt.Errorf("card group %d has two engines", n)
				}
				taken[n] = true
			}
			if e.ID == o.id {
				me, stored = true, e.Groups
			}
		}
		if !me {
			return ErrNotOwner
		}
		share := shareOf(o.id, engines)
		for n := range taken {
			if !taken[n] && len(stored) < share {
				stored = append(stored, int16(n))
			}
		}
		slices.Sort(stored)
		return tx.Exec(`UPDATE engines SET groups = ?::smallint[] WHERE id = ?`, pgArray(stored), o.id).Error
	})
	return stored, err
}

// adopt loads the cards of groups that are in the engine's row but not in its
// memory, and starts to work on them.
func (o *Owner) adopt(ctx context.Context, groups []int16) error {
	if len(groups) == 0 {
		return nil
	}
	started, cards := time.Now(), 0
	o.forget(groups) // left over from a load that failed half way
	for _, c := range o.campaigns() {
		c.mu.Lock()
		loaded := c.cards != nil
		c.mu.Unlock()
		if !loaded {
			continue // it is loaded later, with these groups
		}
		open, err := o.readOpenCards(ctx, c, groups)
		if err != nil {
			return err
		}
		stored, err := o.readStored(ctx, c, open.known)
		if err != nil {
			return err
		}
		c.mu.Lock()
		cards += c.merge(open)
		o.stored.add(stored)
		c.mu.Unlock()
	}
	o.setMine(groups, true)
	// Only now: a card given to the planner before would have been refused.
	o.plan()
	o.logger.Info("card groups taken", zap.Int("groups", len(groups)), zap.Int("now", int(o.owned.Load())), zap.Int("cards", cards), zap.Duration("took", time.Since(started)))
	return nil
}

// forget drops the groups' cards from the memory.
func (o *Owner) forget(groups []int16) {
	var gone [cardgroup.Count]bool
	for _, n := range groups {
		gone[n] = true
	}
	for _, c := range o.campaigns() {
		c.mu.Lock()
		c.forget(&gone)
		c.mu.Unlock()
	}
	o.stored.forget(&gone)
	if o.sharing.Forget != nil {
		o.sharing.Forget(func(cardID string) bool {
			n, ok := groupOf(cardID)
			return ok && gone[n]
		})
	}
}
