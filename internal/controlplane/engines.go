package controlplane

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"sync"
	"time"

	"go.uber.org/zap"

	"ota-platform/internal/cluster"
	"ota-platform/internal/pipeline"
	"ota-platform/internal/store"
)

// Several engines serve the same API. What is in the database is the same on
// each. What an engine has only in memory is asked from all of them, so an
// answer does not depend on the engine that gives it.

// askTimeout bounds the questions to the other engines: one that froze must not
// hold up a page.
const askTimeout = time.Second

// engineState is what only the engine itself knows.
type engineState struct {
	Work              []store.CampaignWork `json:"work"`
	ChannelDepths     map[string]int       `json:"channel_depths"`
	ActiveConnections int                  `json:"active_connections"`
	Connections       int                  `json:"connections"`
	WindowInUse       int64                `json:"window_in_use"`
	WindowCapacity    int64                `json:"window_capacity"`
	QueueDepth        int64                `json:"queue_depth"`
	LimitedBy         string               `json:"limited_by"`
	WaitingForPhone   map[string]int       `json:"waiting_for_phone"` // cards by campaign
}

// SetPeers connects the API with the other engines.
func (a *API) SetPeers(p *cluster.Peers) {
	a.peers, a.campaign.peers = p, p
	p.Handle("state", func(context.Context, []byte) (any, error) { return a.ownState(), nil })
	p.Handle("poke", func(context.Context, []byte) (any, error) {
		a.campaign.coord.Poke()
		return nil, nil
	})
	p.Handle("evict-counters", func(_ context.Context, in []byte) (any, error) {
		var cardID string
		if err := json.Unmarshal(in, &cardID); err != nil {
			return nil, err
		}
		a.counters.EvictCard(cardID)
		return nil, nil
	})
	a.wsHub.share(p)
}

func (a *API) ownState() engineState {
	st := engineState{}
	if a.work != nil {
		st.Work = a.work.Work()
	}
	if a.channelStats != nil {
		st.ChannelDepths = a.channelStats.ChannelDepths()
	}
	if a.queueDepth != nil {
		st.QueueDepth = a.queueDepth()
	}
	if a.waitingForPhone != nil {
		st.WaitingForPhone = a.waitingForPhone()
	}
	if a.smsc == nil {
		return st
	}
	info := a.smsc.Info()
	st.Connections, st.ActiveConnections = info.Connections, a.smsc.ActiveConnections()
	st.WindowInUse, st.WindowCapacity = a.smsc.WindowInUse(), a.smsc.WindowCapacity()
	held := a.smsc.HeldBy()
	switch {
	case held == pipeline.HeldByNoSignal, held == pipeline.HeldByLoad && st.QueueDepth > 0:
		st.LimitedBy = held
	case st.ActiveConnections > 0 && st.WindowInUse >= int64(st.ActiveConnections*info.WindowSize) &&
		(st.QueueDepth > 0 || st.ActiveConnections < st.Connections):
		// There is a sender for every place of all connections: with one of them
		// down, senders wait although the queue in front of them is empty.
		st.LimitedBy = "window"
	case st.QueueDepth > 0 && a.throttle != nil && a.throttle.Queued() > 0:
		st.LimitedBy = "rate"
	}
	return st
}

// limitRank: what holds the SMS of one engine back is shown for all, the most
// important first.
var limitRank = map[string]int{"rate": 1, "window": 2, pipeline.HeldByLoad: 3, pipeline.HeldByNoSignal: 4}

// state adds up the engines. One that does not answer counts as not connected
// to the SMSC.
func (a *API) state(ctx context.Context) engineState {
	sum := a.ownState()
	if a.peers == nil || len(a.peers.Others()) == 0 {
		return sum
	}
	ctx, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()
	var states []*engineState
	if err := a.peers.All(ctx, "state", nil, func(cluster.Engine) any {
		st := &engineState{Connections: sum.Connections}
		states = append(states, st)
		return st
	}); err != nil {
		a.logger.Warn("ask the other engines", zap.Error(err))
	}
	work := map[string]store.CampaignWork{}
	add := func(list []store.CampaignWork) {
		for _, w := range list {
			t, ok := work[w.CampaignID]
			if !ok {
				t = store.CampaignWork{CampaignID: w.CampaignID, Cards: map[string]int{}}
			}
			t.ToPlan += w.ToPlan
			for status, n := range w.Cards {
				t.Cards[status] += n
			}
			work[w.CampaignID] = t
		}
	}
	add(sum.Work)
	depths, phones := map[string]int{}, map[string]int{}
	addPhones := func(m map[string]int) {
		for id, n := range m {
			phones[id] += n
		}
	}
	addPhones(sum.WaitingForPhone)
	for k, n := range sum.ChannelDepths {
		depths[k] += n
	}
	for _, st := range states {
		add(st.Work)
		addPhones(st.WaitingForPhone)
		for k, n := range st.ChannelDepths {
			depths[k] += n
		}
		sum.Connections += st.Connections
		sum.ActiveConnections += st.ActiveConnections
		sum.WindowInUse += st.WindowInUse
		sum.WindowCapacity += st.WindowCapacity
		sum.QueueDepth += st.QueueDepth
		if limitRank[st.LimitedBy] > limitRank[sum.LimitedBy] {
			sum.LimitedBy = st.LimitedBy
		}
	}
	sum.WaitingForPhone = phones
	sum.ChannelDepths, sum.Work = depths, make([]store.CampaignWork, 0, len(work))
	for _, w := range work {
		sum.Work = append(sum.Work, w)
	}
	slices.SortFunc(sum.Work, func(x, y store.CampaignWork) int {
		return cmp.Or(cmp.Compare(y.ToPlan, x.ToPlan), cmp.Compare(x.CampaignID, y.CampaignID))
	})
	return sum
}

// engineView is an engine in the API.
type engineView struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	StartedAt  time.Time `json:"started_at"`
	CanSend    bool      `json:"can_send"`
	CardGroups int       `json:"card_groups"`
}

func (a *API) engineViews() []engineView {
	out := []engineView{}
	if a.peers == nil {
		return out
	}
	for _, e := range a.peers.Engines() {
		out = append(out, engineView{ID: e.ID.String(), Name: e.Name, StartedAt: e.StartedAt.UTC(), CanSend: e.Ready, CardGroups: len(e.Groups)})
	}
	return out
}

// evictCounters makes the engine that has the card read its counters again.
func (a *API) evictCounters(ctx context.Context, cardID string) error {
	if a.counters != nil {
		a.counters.EvictCard(cardID)
	}
	if a.peers == nil {
		return nil
	}
	return a.peers.All(ctx, "evict-counters", cardID, nil)
}

const (
	wsListenEvery = 2 * time.Second
	wsListenLife  = 3 * wsListenEvery
	wsSendEvery   = 100 * time.Millisecond
	wsQueue       = 10000
)

// share exchanges events with the hubs of the other engines. An engine to which
// consoles are connected says so every few seconds, and gets the events of the
// others; without consoles nothing is sent.
func (h *WSHub) share(p *cluster.Peers) {
	h.peers, h.out = p, make(chan *WSEvent, wsQueue)
	p.Handle("ws-listen", func(_ context.Context, in []byte) (any, error) {
		var url string
		if err := json.Unmarshal(in, &url); err != nil {
			return nil, err
		}
		h.mu.Lock()
		if h.listeners == nil {
			h.listeners = map[string]time.Time{}
		}
		h.listeners[url] = time.Now().Add(wsListenLife)
		h.mu.Unlock()
		return nil, nil
	})
	p.Handle("ws-events", func(_ context.Context, in []byte) (any, error) {
		var events []*WSEvent
		if err := json.Unmarshal(in, &events); err != nil {
			return nil, err
		}
		for _, ev := range events {
			h.show(ev)
		}
		return nil, nil
	})
}

// RunSharing exchanges the events until ctx ends.
func (h *WSHub) RunSharing(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(wsListenEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			case <-h.joined:
			}
			h.listen(ctx)
		}
	}()
	ticker := time.NewTicker(wsSendEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		var events []*WSEvent
		for len(h.out) > 0 && len(events) < wsQueue {
			events = append(events, <-h.out)
		}
		if len(events) == 0 {
			continue
		}
		var wg sync.WaitGroup
		for _, url := range h.listening() {
			wg.Add(1)
			go func() {
				defer wg.Done()
				call, cancel := context.WithTimeout(ctx, askTimeout)
				defer cancel()
				if err := h.peers.Call(call, url, "ws-events", events, nil); err != nil && ctx.Err() == nil {
					h.logger.Debug("events not passed on", zap.Error(err))
				}
			}()
		}
		wg.Wait()
	}
}

// listen asks the other engines for their events if a console is connected.
func (h *WSHub) listen(ctx context.Context) {
	h.mu.RLock()
	n := len(h.clients)
	h.mu.RUnlock()
	if n == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()
	if err := h.peers.All(ctx, "ws-listen", h.peers.URL(), nil); err != nil {
		h.logger.Debug("ask for events", zap.Error(err))
	}
}

// listening returns the engines that want events.
func (h *WSHub) listening() []string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	var out []string
	for url, until := range h.listeners {
		if time.Now().Before(until) {
			out = append(out, url)
		}
	}
	return out
}

// passOn queues the event for the other engines, if one wants it.
func (h *WSHub) passOn(event *WSEvent) {
	if h.out == nil || len(h.listening()) == 0 {
		return
	}
	select {
	case h.out <- event:
	default: // a console that misses an event reads the page again
	}
}
