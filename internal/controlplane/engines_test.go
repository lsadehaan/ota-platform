package controlplane_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"go.uber.org/zap"

	"ota-platform/internal/cluster"
	"ota-platform/internal/controlplane"
	"ota-platform/internal/pgstore"
	"ota-platform/internal/pipeline"
	"ota-platform/internal/store"
)

// twoEngines is the directory of both.
type twoEngines struct {
	cluster.Directory
	id  uuid.UUID
	all *[2]cluster.Engine
}

func (d twoEngines) ID() uuid.UUID             { return d.id }
func (d twoEngines) Engines() []cluster.Engine { return d.all[:] }

type fakeWork struct {
	id  string
	pok *atomic.Int64
	noEngine
}

func (w fakeWork) Work() []store.CampaignWork {
	return []store.CampaignWork{{CampaignID: w.id, ToPlan: 10, Cards: map[string]int{"queued": 2}}}
}
func (fakeWork) ChannelDepths() map[string]int { return map[string]int{"activate": 3} }
func (w fakeWork) EvictCard(string)            { w.pok.Add(1) }
func (w fakeWork) Poke()                       { w.pok.Add(1) }

// newEngines returns two engines on one database, and how often the second was
// told something.
func newEngines(t *testing.T) (first, second *env, hubs [2]*controlplane.WSHub, told *atomic.Int64) {
	t.Helper()
	first = newEnv(t)
	told = &atomic.Int64{}
	var all [2]cluster.Engine
	var envs [2]*env
	campaign := uuid.NewString()
	for i := range envs {
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		log := zap.NewNop()
		w := fakeWork{id: campaign, pok: told}
		if i == 0 {
			w.pok = &atomic.Int64{}
		}
		hub := controlplane.NewWSHub(log)
		go hub.Run(ctx)
		qs := pgstore.NewQueryStore(first.db)
		svc := controlplane.NewCampaignService(first.db, w, qs, hub, log)
		api, err := controlplane.NewAPI(first.db, svc, qs, first.ks, pgstore.NewCardCounterReader(first.db, log), hub, log)
		if err != nil {
			t.Fatal(err)
		}
		api.SetWork(w)
		api.SetChannelStats(w)
		api.SetCounterEvicter(w)
		api.SetSMSCLink(fakeLink{}, pipeline.NewLinkGate(), func() int64 { return 7 })
		srv := httptest.NewUnstartedServer(nil)
		all[i] = cluster.Engine{ID: uuid.New(), URL: "http://" + srv.Listener.Addr().String(), Name: []string{"one", "two"}[i], Ready: i == 0, Groups: make([]int16, 100+i)}
		peers := cluster.NewPeers(&cluster.Config{Key: strings.Repeat("k", 32), URL: all[i].URL}, twoEngines{id: all[i].ID, all: &all}, log)
		api.SetPeers(peers)
		srv.Config.Handler = peers.Handler()
		srv.Start()
		t.Cleanup(srv.Close)
		envs[i] = &env{t: t, db: first.db, svc: svc, api: api, router: api.SetupRouter(), ks: first.ks}
		hubs[i] = hub
	}
	return envs[0], envs[1], hubs, told
}

// Each engine answers for all.
func TestAPIOfSeveralEngines(t *testing.T) {
	first, second, _, told := newEngines(t)
	for _, e := range []*env{first, second} {
		v := e.must(200, "GET", "/api/v1/smsc/link", nil).data()
		if v["state"] != "partly_bound" || v["connections"] != float64(4) || v["active_connections"] != float64(2) ||
			v["window_in_use"] != float64(6) || v["window_capacity"] != float64(40) || v["queue_depth"] != float64(14) {
			t.Fatalf("link: %v", v)
		}
		q := e.must(200, "GET", "/api/v1/debug/queues", nil).data()
		if d := q["channel_depths"].(map[string]any)["activate"]; d != float64(6) {
			t.Fatalf("queues: %v", q)
		}
		c := q["campaigns"].([]any)[0].(map[string]any)
		if len(q["campaigns"].([]any)) != 1 || c["to_plan"] != float64(20) || c["cards"].(map[string]any)["queued"] != float64(4) {
			t.Fatalf("campaigns: %v", q["campaigns"])
		}
		if n := len(q["engines"].([]any)); n != 2 {
			t.Fatalf("%d engines", n)
		}
		h := e.must(200, "GET", "/api/v1/monitoring/health", nil)
		if !strings.Contains(string(h.Raw), "100 of 256 card groups") || !strings.Contains(string(h.Raw), "101 of 256 card groups, no link to the SMSC") {
			t.Fatalf("health: %s", h.Raw)
		}
	}
	// A new counter counts once every engine has forgotten the old one.
	f := first.fixture("p", 1)
	path := "/api/v1/cards/" + f.cardIDs[0] + "/counters/" + f.appID
	first.must(200, "PUT", path, map[string]any{"counter": 5000})
	if told.Load() != 1 {
		t.Fatalf("the other engine was told %d times", told.Load())
	}
}

// A console connected to one engine sees the events of all.
func TestEventsOfSeveralEngines(t *testing.T) {
	_, _, hubs, _ := newEngines(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for _, h := range hubs {
		go h.RunSharing(ctx)
	}
	srv := httptest.NewServer(http.HandlerFunc(hubs[0].HandleWebSocket))
	defer srv.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"action":"subscribe","topic":"campaign:mine"}`)); err != nil {
		t.Fatal(err)
	}
	// Until the second engine has heard that a console is there.
	_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	heard := make(chan struct{})
	go func() {
		for {
			hubs[1].Broadcast(&controlplane.WSEvent{Type: "hello"})
			select {
			case <-heard:
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
	}()
	var lines [][]byte // one message holds one or more events, one per line
	read := func() (ev controlplane.WSEvent, err error) {
		if len(lines) == 0 {
			_, m, err := conn.ReadMessage()
			if err != nil {
				return ev, err
			}
			lines = bytes.Split(m, []byte("\n"))
		}
		err = json.Unmarshal(lines[0], &ev)
		lines = lines[1:]
		return ev, err
	}
	next := func() (string, error) {
		for {
			if ev, err := read(); err != nil || ev.Type != "hello" {
				return ev.Type + " " + ev.CampaignID, err
			}
		}
	}
	if _, err := read(); err != nil {
		t.Fatal(err)
	}
	close(heard)
	hubs[1].BroadcastToCampaign("other", &controlplane.WSEvent{Type: "card_status", CampaignID: "other", CardID: "c"})
	hubs[1].BroadcastToCampaign("mine", &controlplane.WSEvent{Type: "card_status", CampaignID: "mine", CardID: "c"})
	hubs[1].Broadcast(&controlplane.WSEvent{Type: "campaign_status", CampaignID: "other"})
	hubs[0].Broadcast(&controlplane.WSEvent{Type: "own", CampaignID: "other"})
	var got []string
	for range 3 {
		ev, err := next()
		if err != nil {
			t.Fatalf("after %v: %v", got, err)
		}
		got = append(got, ev)
	}
	slices.Sort(got)
	if !slices.Equal(got, []string{"campaign_status other", "card_status mine", "own other"}) {
		t.Fatalf("events %v", got)
	}
	_ = conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	if ev, err := next(); err == nil {
		t.Fatalf("one more event: %s", ev)
	}
}
