package pgstore

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"ota-platform/internal/cardgroup"
	"ota-platform/internal/cluster"
	"ota-platform/internal/db"
	"ota-platform/internal/execstate"
	"ota-platform/internal/executor"
	"ota-platform/internal/pipeline"
	"ota-platform/internal/store"
)

const (
	campaignsEvery = 500 * time.Millisecond
	// firstStep is the sequence of every campaign's first command.
	firstStep = 1
)

// Owner is the engine's claim on its cards and its memory of them. How the
// engines share the cards is in engines.go.
//
// It knows each of its cards in a running or paused campaign that has not ended:
// whether it still has to be sent, what it waits for, and in which campaign it
// is busy. Nobody else changes these cards. So a card is sent to, answered and
// timed out without reading the database, which only gets the new states.
//
// A card runs one campaign at a time. The others wait with their card in
// status "queued" and go in the order in which the campaigns started.
type Owner struct {
	db     *gorm.DB
	id     uuid.UUID
	name   string
	logger *zap.Logger
	poke   chan struct{}

	sharing      Sharing
	stopRenewing context.CancelFunc // set by Start
	onLost       func(error)        // set by Start
	unready      atomic.Bool
	engines      atomic.Pointer[[]cluster.Engine]

	gates   [cardgroup.Count]groupGate
	owned   atomic.Int32 // gates that are mine
	leaving []int16      // no longer mine and still in the engine's row

	// loads is held for reading while a campaign is loaded, and for writing
	// while the groups in memory change.
	loads sync.RWMutex

	stored storedAnswers

	mu    sync.RWMutex
	camps map[uuid.UUID]*ownedCampaign
	order []*ownedCampaign // by start
	other map[string]otherStatus
}

// otherStatus is the status of a campaign that is not in memory: an aborted
// one can still have thousands of activations queued.
type otherStatus struct {
	status string
	read   time.Time
}

const otherStatusLife = 2 * time.Second

var _ executor.LeaseStore = (*Owner)(nil)

// ownedCampaign is a running or paused campaign.
type ownedCampaign struct {
	id        uuid.UUID
	key       string // id as text
	startedAt time.Time
	createdAt time.Time

	mu         sync.Mutex
	status     string
	throttle   int
	sendWindow json.RawMessage
	workRev    int64

	// The cards that had not ended when the campaign was loaded, by id. A card
	// that nothing has happened to is only here: pending at the first step.
	cards []uuid.UUID
	marks []cardMark
	next  int // cards before it were given to the planner

	touched map[uuid.UUID]*ownedCard
	todo    []uuid.UUID // touched cards for the planner

	// While states are read from the database no card is dropped from memory:
	// what was read may be from before its end.
	loading bool
	ended   []uuid.UUID
}

type cardMark uint8

const (
	cardWaits   cardMark = iota // nothing has happened to it
	cardTouched                 // see touched
	cardEnded
)

type ownedCard struct {
	state *execstate.CardState
	at    time.Time // of the state
	holds bool      // the card is busy in this campaign
}

// NewOwner creates the owner. name tells people which engine it is.
func NewOwner(database *gorm.DB, name string, logger *zap.Logger) *Owner {
	return &Owner{db: database, id: uuid.New(), name: name, logger: logger, poke: make(chan struct{}, 1),
		camps: map[uuid.UUID]*ownedCampaign{}, other: map[string]otherStatus{}}
}

// ID is the engine's id, new at every start.
func (o *Owner) ID() uuid.UUID { return o.id }

type campaignRow struct {
	ID         uuid.UUID       `gorm:"column:id"`
	Status     string          `gorm:"column:status"`
	WorkRev    int64           `gorm:"column:work_rev"`
	StartedAt  time.Time       `gorm:"column:started_at"`
	CreatedAt  time.Time       `gorm:"column:created_at"`
	Throttle   int             `gorm:"column:throttle"`
	SendWindow json.RawMessage `gorm:"column:send_window"`
}

// refresh follows the status of the campaigns and loads the cards of new ones
// (wait: before it returns, else in the background).
func (o *Owner) refresh(ctx context.Context, wait bool) error {
	var rows []campaignRow
	if err := o.db.WithContext(ctx).Raw(`
		SELECT id, status, work_rev, COALESCE(started_at, created_at) AS started_at, created_at,
		       COALESCE(throttle_sms_per_sec, 0) AS throttle, send_window
		FROM campaigns WHERE status IN ('running', 'paused')
		ORDER BY 4, 5, 1`).Scan(&rows).Error; err != nil {
		return err
	}
	var loads []func() error
	mayLoad := o.loads.TryRLock() // else the groups are just changing: next time
	if mayLoad {
		defer o.loads.RUnlock()
	}
	order := make([]*ownedCampaign, 0, len(rows))
	o.mu.Lock()
	camps := make(map[uuid.UUID]*ownedCampaign, len(rows))
	for _, r := range rows {
		c := o.camps[r.ID]
		if c == nil {
			c = &ownedCampaign{id: r.ID, key: r.ID.String(), workRev: -1, touched: map[uuid.UUID]*ownedCard{}}
		}
		c.mu.Lock()
		c.startedAt, c.createdAt = r.StartedAt, r.CreatedAt
		c.throttle, c.sendWindow = r.Throttle, r.SendWindow
		if r.Status == "running" && c.status == "paused" {
			c.planAgain()
		}
		c.status = r.Status
		if mayLoad && c.workRev != r.WorkRev && !c.loading {
			c.loading = true
			rev := r.WorkRev // read before the states: a later change loads again
			loads = append(loads, func() error { return o.load(ctx, c, rev) })
		}
		c.mu.Unlock()
		camps[r.ID] = c
		order = append(order, c)
	}
	o.camps, o.order = camps, order
	for id, st := range o.other {
		if time.Since(st.read) >= otherStatusLife {
			delete(o.other, id)
		}
	}
	o.mu.Unlock()

	for _, load := range loads {
		if wait {
			if err := load(); err != nil {
				return err
			}
			continue
		}
		o.loads.RLock() // held by this call too, so it does not wait
		go func() {
			defer o.loads.RUnlock()
			if err := load(); err != nil && ctx.Err() == nil {
				o.logger.Error("load the cards of a campaign, trying again", zap.Error(err))
			}
		}()
	}
	return nil
}

// planAgain gives the cards that still have to be sent to the planner again:
// the activations of a paused campaign were dropped. One that was not is
// recognised as repeated.
func (c *ownedCampaign) planAgain() {
	c.next = 0
	c.todo = c.todo[:0]
	for id, t := range c.touched {
		if t.state.Status == "pending" || t.state.Status == "queued" {
			c.todo = append(c.todo, id)
		}
	}
}

// openCards are the cards of a campaign that have not ended, as stored. There
// can be millions, and nothing has happened yet to nearly all: of these the id
// is enough.
type openCards struct {
	ids   []uuid.UUID // all of them, sorted
	known []loadedCard
}

// loadedCard is a card that something has happened to.
type loadedCard struct {
	id    uuid.UUID
	state execstate.CardState
	at    time.Time
}

// load reads the campaign's cards that have not ended and adds those that are
// new to the memory.
func (o *Owner) load(ctx context.Context, c *ownedCampaign, rev int64) error {
	started := time.Now()
	open, err := o.readOpenCards(ctx, c, o.mineNow())
	c.mu.Lock()
	first := c.cards == nil
	c.mu.Unlock()
	var stored []pipeline.CardEvent
	if err == nil && first {
		stored, err = o.readStored(ctx, c, open.known)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loading = false
	defer func() {
		for _, id := range c.ended {
			c.drop(id)
		}
		c.ended = nil
	}()
	if err != nil {
		return err // workRev is still the old one: the next refresh loads again
	}
	added := 0
	if c.cards == nil {
		added = c.merge(open)
		o.stored.add(stored)
	} else {
		for i := range open.known {
			r := &open.known[i]
			if have := c.look(r.id); have == nil || have.state.TransitionSeq < r.state.TransitionSeq { // else the memory is ahead
				c.know(r)
				added++
			}
		}
		for _, id := range open.ids {
			if c.look(id) == nil {
				c.know(&loadedCard{id: id, at: c.startedAt, state: execstate.CardState{CampaignID: c.key, CurrentStep: firstStep, Status: "pending"}})
				added++
			}
		}
	}
	c.workRev = rev
	o.logger.Info("campaign loaded", zap.String("campaign_id", c.key), zap.Int("cards", added), zap.Duration("took", time.Since(started)))
	return nil
}

// know takes in a card that something has happened to.
func (c *ownedCampaign) know(r *loadedCard) {
	if n, ok := c.find(r.id); ok {
		c.marks[n] = cardTouched
	}
	st := r.state
	c.touched[r.id] = &ownedCard{state: &st, at: r.at, holds: r.busy()}
	if st.Status == "pending" || st.Status == "queued" {
		c.todo = append(c.todo, r.id)
	}
}

// merge adds the open cards of groups that were not in memory.
// The planner then starts from the first card again.
func (c *ownedCampaign) merge(open openCards) int {
	total := len(c.cards) + len(open.ids)
	cards, marks := make([]uuid.UUID, 0, total), make([]cardMark, 0, total)
	n := 0
	for _, id := range open.ids {
		for ; n < len(c.cards) && bytes.Compare(c.cards[n][:], id[:]) < 0; n++ {
			cards, marks = append(cards, c.cards[n]), append(marks, c.marks[n])
		}
		cards, marks = append(cards, id), append(marks, cardWaits)
	}
	c.cards, c.marks, c.next = append(cards, c.cards[n:]...), append(marks, c.marks[n:]...), 0
	for i := range open.known {
		c.know(&open.known[i])
	}
	return len(open.ids)
}

// forget drops the cards of the groups.
func (c *ownedCampaign) forget(gone *[cardgroup.Count]bool) {
	n, next := 0, c.next
	for i, id := range c.cards {
		if gone[cardgroup.Of(id)] {
			if i < c.next {
				next--
			}
			continue
		}
		c.cards[n], c.marks[n] = id, c.marks[i]
		n++
	}
	c.cards, c.marks, c.next = c.cards[:n], c.marks[:n], next
	for id := range c.touched {
		if gone[cardgroup.Of(id)] {
			delete(c.touched, id)
		}
	}
	c.todo = slices.DeleteFunc(c.todo, func(id uuid.UUID) bool { return gone[cardgroup.Of(id)] })
}

func (r *loadedCard) untouched() bool {
	return r.state.Status == "pending" && r.state.TransitionSeq == 0
}

// busy: the campaign had sent to the card and not finished with it, so it had
// the card. See blockedBy for two campaigns that say so.
func (r *loadedCard) busy() bool {
	st := &r.state
	return waitsForAnswer(st.Status) || st.Status == "pending" && (st.CurrentStep > firstStep || st.RetryCount > 0 || st.Counter != 0)
}

// readOpenCards reads the campaign's cards of the groups that have not ended.
func (o *Owner) readOpenCards(ctx context.Context, c *ownedCampaign, groups []int16) (openCards, error) {
	var out openCards
	since, err := CampaignSince(ctx, o.db, c.id)
	if err != nil {
		return out, err
	}
	rows, err := o.db.WithContext(ctx).Raw(`
		SELECT card_id, status, current_step, retry_count, transition_seq, counter, COALESCE(last_msg_id::text, ''), may_have_run, updated_at
		FROM campaign_cards(?, ?) WHERE card_group = ANY(?::smallint[]) AND status NOT IN ('completed', 'failed', 'unknown', 'skipped')`,
		c.id, since, pgArray(groups)).Rows()
	if err != nil {
		return out, fmt.Errorf("read the open cards of campaign %s: %w", c.key, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		r := loadedCard{state: execstate.CardState{CampaignID: c.key}}
		var mayHaveRun string
		if err := rows.Scan(&r.id, &r.state.Status, &r.state.CurrentStep, &r.state.RetryCount, &r.state.TransitionSeq, &r.state.Counter,
			&r.state.LastMsgID, &mayHaveRun, &r.at); err != nil {
			return out, err
		}
		if mayHaveRun != "" {
			r.state.MayHaveRun = strings.Split(mayHaveRun, ",")
		}
		out.ids = append(out.ids, r.id)
		if !r.untouched() {
			out.known = append(out.known, r)
		}
	}
	if err := rows.Err(); err != nil {
		return out, fmt.Errorf("read the open cards of campaign %s: %w", c.key, err)
	}
	slices.SortFunc(out.ids, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	return out, nil
}

// ---- one campaign; the caller has c.mu ----

func (c *ownedCampaign) find(card uuid.UUID) (int, bool) {
	return slices.BinarySearchFunc(c.cards, card, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
}

// look returns what is known of the card, or nil.
func (c *ownedCampaign) look(card uuid.UUID) *ownedCard {
	if t := c.touched[card]; t != nil {
		known := *t
		return &known
	}
	if n, ok := c.find(card); ok && c.marks[n] == cardWaits {
		return &ownedCard{state: &execstate.CardState{CampaignID: c.key, CurrentStep: firstStep, Status: "pending"}, at: c.startedAt}
	}
	return nil
}

// touch returns the card for a change, or nil.
func (c *ownedCampaign) touch(card uuid.UUID) *ownedCard {
	if t := c.touched[card]; t != nil {
		return t
	}
	t := c.look(card)
	if t != nil {
		c.touched[card] = t
		if n, ok := c.find(card); ok {
			c.marks[n] = cardTouched
		}
	}
	return t
}

// drop forgets the card if it has ended.
func (c *ownedCampaign) drop(card uuid.UUID) {
	if t := c.touched[card]; t == nil || !execstate.IsFinalStatus(t.state.Status) {
		return
	}
	delete(c.touched, card)
	if n, ok := c.find(card); ok {
		c.marks[n] = cardEnded
	}
}

func waitsForAnswer(status string) bool {
	switch status {
	case "awaiting_dlr", "awaiting_por", "awaiting_session", "in_session":
		return true
	}
	return false
}

// ---- card states ----

func (o *Owner) campaign(id string) *ownedCampaign {
	u, err := uuid.Parse(id)
	if err != nil {
		return nil
	}
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.camps[u]
}

func (o *Owner) campaigns() []*ownedCampaign {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.order // replaced, never changed
}

// GetCampaignStatus returns the campaign's status, at most half a second old
// while it runs.
func (o *Owner) GetCampaignStatus(ctx context.Context, campaignID string) (string, error) {
	if c := o.campaign(campaignID); c != nil {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.status, nil
	}
	o.mu.RLock()
	known := o.other[campaignID]
	o.mu.RUnlock()
	if time.Since(known.read) < otherStatusLife {
		return known.status, nil
	}
	var status []string
	if err := o.db.WithContext(ctx).Raw(`SELECT status FROM campaigns WHERE id::text = ?`, campaignID).Scan(&status).Error; err != nil {
		return "", fmt.Errorf("campaign status: %w", err)
	}
	if len(status) == 0 {
		return "", nil
	}
	o.mu.Lock()
	o.other[campaignID] = otherStatus{status[0], time.Now()}
	o.mu.Unlock()
	return status[0], nil
}

// GetCardState returns the card's state in the campaign: from memory, or for
// a card that has ended from the database. It is nil if the card is not in the
// campaign, and must not be changed.
func (o *Owner) GetCardState(ctx context.Context, campaignID, cardID string) (*execstate.CardState, error) {
	camp, err := uuid.Parse(campaignID)
	card, cardErr := uuid.Parse(cardID)
	if err != nil || cardErr != nil {
		return nil, nil
	}
	if c := o.campaign(campaignID); c != nil {
		c.mu.Lock()
		t := c.look(card)
		c.mu.Unlock()
		if t != nil {
			return t.state, nil
		}
	}
	since, err := CampaignSince(ctx, o.db, camp)
	if err != nil {
		return nil, err
	}
	var row db.CardExecutionState
	err = o.db.WithContext(ctx).Raw(`SELECT * FROM campaign_cards(?, ?) WHERE card_group = card_group(?) AND card_id = ?`,
		camp, since, card, card).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get card state: %w", err)
	}
	if !execstate.IsFinalStatus(row.Status) {
		return nil, nil // just started or retried: the card is being loaded, and nothing was sent to it yet
	}
	st := &execstate.CardState{CampaignID: campaignID, CurrentStep: row.CurrentStep, Status: row.Status, RetryCount: row.RetryCount,
		TransitionSeq: row.TransitionSeq, Counter: row.Counter}
	if row.LastMsgID != nil {
		st.LastMsgID = row.LastMsgID.String()
	}
	return st, nil
}

// SetCardState puts the card's new state in the memory.
func (o *Owner) SetCardState(_ context.Context, campaignID, cardID string, state *execstate.CardState) error {
	c := o.campaign(campaignID)
	card, err := uuid.Parse(cardID)
	if c == nil || err != nil {
		return err // the campaign has ended: nothing to remember
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if t := c.touch(card); t != nil {
		c.touched[card] = &ownedCard{state: state, at: time.Now(), holds: t.holds}
	}
	return nil
}

// EvictCardState forgets a card whose final state is committed.
func (o *Owner) EvictCardState(campaignID, cardID string) {
	c := o.campaign(campaignID)
	card, err := uuid.Parse(cardID)
	if c == nil || err != nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.loading {
		c.ended = append(c.ended, card)
		return
	}
	c.drop(card)
}

// ---- one campaign at a time per card ----
//
// The caller has the card's lock (executor), so the answers of several
// campaigns belong together.

// Acquire makes the card busy in the campaign, unless it is busy in another
// one or a running campaign that started earlier still has to send to it.
// Then it returns false and that campaign.
func (o *Owner) Acquire(_ context.Context, cardID, campaignID string) (bool, string, error) {
	card, err := uuid.Parse(cardID)
	if err != nil {
		return false, "", err
	}
	me := o.campaign(campaignID)
	if me == nil {
		return false, "", fmt.Errorf("campaign %s does not run", campaignID)
	}
	if by := o.blockedBy(card, me); by != "" {
		return false, by, nil
	}
	for _, c := range o.campaigns() {
		c.mu.Lock()
		if c == me {
			if t := c.touch(card); t != nil {
				t.holds = true
			}
		} else if t := c.touched[card]; t != nil {
			t.holds = false // paused between two messages: it queues again
		}
		c.mu.Unlock()
	}
	return true, campaignID, nil
}

// blockedBy returns the campaign that the card has to wait for before me: the
// one that waits for its answer, else the one that is between two messages to
// it, else the first that started before me and still has to send to it.
func (o *Owner) blockedBy(card uuid.UUID, me *ownedCampaign) string {
	me.mu.Lock()
	mine := ownedCard{}
	if t := me.touched[card]; t != nil {
		mine = *t
	}
	me.mu.Unlock()
	earlier, blocker := true, ""
	for _, c := range o.campaigns() {
		if c == me {
			earlier = false
			continue
		}
		c.mu.Lock()
		t, running := c.look(card), c.status == "running"
		c.mu.Unlock()
		switch {
		case t == nil:
		case waitsForAnswer(t.state.Status):
			return c.key
		case !running || t.state.Status != "pending" && t.state.Status != "queued":
		case t.holds && t.state.Status == "pending":
			// Only after a restart both can have it: one gave way when it was
			// paused, which is not stored. The other one was busy later.
			if !mine.holds || t.at.After(mine.at) {
				return c.key
			}
		case earlier && !mine.holds && blocker == "":
			blocker = c.key
		}
	}
	return blocker
}

// Release ends the card's work in the campaign.
func (o *Owner) Release(_ context.Context, cardID, campaignID string) error {
	c := o.campaign(campaignID)
	card, err := uuid.Parse(cardID)
	if c == nil || err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if t := c.touched[card]; t != nil {
		t.holds = false
	}
	return nil
}

// NextQueued returns the card's waiting campaign that started first, or nil.
func (o *Owner) NextQueued(_ context.Context, cardID string) (*executor.QueuedCard, error) {
	card, err := uuid.Parse(cardID)
	if err != nil {
		return nil, err
	}
	for _, c := range o.campaigns() {
		c.mu.Lock()
		t := c.touched[card]
		waits := t != nil && c.status == "running" && t.state.Status == "queued"
		c.mu.Unlock()
		if waits {
			return queuedCard(c, card, t.state), nil
		}
	}
	return nil, nil
}

func queuedCard(c *ownedCampaign, card uuid.UUID, st *execstate.CardState) *executor.QueuedCard {
	return &executor.QueuedCard{CampaignID: c.key, CardID: card.String(), Step: st.CurrentStep, RetryCount: st.RetryCount}
}

// ReadyQueued lists the queued cards that could go now: the campaign they
// waited for was paused or aborted.
func (o *Owner) ReadyQueued(context.Context) ([]executor.QueuedCard, error) {
	var out []executor.QueuedCard
	for _, c := range o.campaigns() {
		c.mu.Lock()
		waiting := map[uuid.UUID]*execstate.CardState{}
		if c.status == "running" {
			for id, t := range c.touched {
				if t.state.Status == "queued" {
					waiting[id] = t.state
				}
			}
		}
		c.mu.Unlock()
		for id, st := range waiting {
			if o.blockedBy(id, c) == "" {
				out = append(out, *queuedCard(c, id, st))
			}
		}
	}
	return out, nil
}

// Overdue lists the cards waiting longer than timeout for an answer.
func (o *Owner) Overdue(_ context.Context, timeout time.Duration) ([]executor.OverdueCard, error) {
	before := time.Now().Add(-timeout)
	var out []executor.OverdueCard
	for _, c := range o.campaigns() {
		c.mu.Lock()
		for id, t := range c.touched {
			if waitsForAnswer(t.state.Status) && t.at.Before(before) {
				out = append(out, executor.OverdueCard{CampaignID: c.key, CardID: id.String(), MsgID: t.state.LastMsgID, Status: t.state.Status})
			}
		}
		c.mu.Unlock()
	}
	return out, nil
}

// ActiveCampaign returns the campaign the card is busy in, or "". A message
// from the card that names no command belongs to it.
func (o *Owner) ActiveCampaign(_ context.Context, cardID string) (string, error) {
	card, err := uuid.Parse(cardID)
	if err != nil {
		return "", err
	}
	holder := ""
	for _, c := range o.campaigns() {
		c.mu.Lock()
		t := c.touched[card]
		busy, holds := t != nil && waitsForAnswer(t.state.Status), t != nil && t.holds
		c.mu.Unlock()
		if busy {
			return c.key, nil
		}
		if holds && holder == "" {
			holder = c.key
		}
	}
	return holder, nil
}

// ---- the planner's side ----

// Runnable lists the running campaigns that have cards for the planner. While
// one is being loaded those that started after it wait: they could have the
// same cards.
func (o *Owner) Runnable() []pipeline.RunnableCampaign {
	var out []pipeline.RunnableCampaign
	for _, c := range o.campaigns() {
		c.mu.Lock()
		if c.cards == nil {
			c.mu.Unlock()
			break
		}
		if c.status == "running" && (c.next < len(c.cards) || len(c.todo) > 0) {
			out = append(out, pipeline.RunnableCampaign{ID: c.key, Throttle: c.throttle, SendWindow: c.sendWindow})
		}
		c.mu.Unlock()
	}
	return out
}

// TakeCards returns activations for the next n cards of the campaign, none if
// there are no more or it does not run.
func (o *Owner) TakeCards(campaignID string, n int) []pipeline.CardEvent {
	c := o.campaign(campaignID)
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.status != "running" {
		return nil
	}
	now := time.Now()
	out := make([]pipeline.CardEvent, 0, n)
	add := func(card uuid.UUID, step, retry int) {
		out = append(out, pipeline.CardEvent{Type: "card.activate", EventID: uuid.NewString(), CardID: card.String(), CampaignID: c.key,
			Step: step, RetryCount: retry, Timestamp: now})
	}
	for len(out) < n && len(c.todo) > 0 {
		card := c.todo[0]
		c.todo = c.todo[1:]
		if t := c.touched[card]; t != nil && (t.state.Status == "pending" || t.state.Status == "queued") {
			add(card, t.state.CurrentStep, t.state.RetryCount)
		}
	}
	for ; len(out) < n && c.next < len(c.cards); c.next++ {
		if c.marks[c.next] == cardWaits {
			add(c.cards[c.next], firstStep, 0)
		}
	}
	return out
}

// Work reports the campaigns in memory.
func (o *Owner) Work() []store.CampaignWork {
	out := []store.CampaignWork{}
	for _, c := range o.campaigns() {
		c.mu.Lock()
		w := store.CampaignWork{CampaignID: c.key, ToPlan: len(c.todo), Cards: map[string]int{}}
		for _, m := range c.marks[min(c.next, len(c.marks)):] {
			if m == cardWaits {
				w.ToPlan++
			}
		}
		for _, t := range c.touched {
			w.Cards[t.state.Status]++
		}
		c.mu.Unlock()
		out = append(out, w)
	}
	slices.SortStableFunc(out, func(a, b store.CampaignWork) int { return cmp.Compare(b.ToPlan, a.ToPlan) })
	return out
}
