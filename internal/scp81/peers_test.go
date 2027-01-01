package scp81

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"ota-platform/internal/cardgroup"
	"ota-platform/internal/cluster"
	"ota-platform/internal/derive"
	"ota-platform/internal/keystore"
	"ota-platform/pkg/expanded"
	"ota-platform/pkg/scp81"
)

// oneOwner says that one engine has all cards.
type oneOwner struct {
	id    uuid.UUID
	owner *cluster.Engine
}

func (d oneOwner) ID() uuid.UUID             { return d.id }
func (d oneOwner) Engines() []cluster.Engine { return []cluster.Engine{*d.owner} }
func (d oneOwner) Mine(string) bool          { return d.owner.ID == d.id }
func (d oneOwner) Elsewhere(string) *cluster.Engine {
	if d.owner.ID == d.id {
		return nil
	}
	return d.owner
}

// newFront returns an engine with the card's campaign and a second engine to
// which the card connects.
func newFront(t *testing.T) (owner, front *env) {
	t.Helper()
	t.Setenv("TMPDIR", os.TempDir())
	has := &cluster.Engine{ID: uuid.New(), Name: "owner"}
	peers := func(id uuid.UUID) *cluster.Peers {
		return cluster.NewPeers(&cluster.Config{Key: strings.Repeat("k", 32)}, oneOwner{id, has}, zap.NewNop())
	}
	owner = newEnvPeers(t, twoStepPlan(t), fmt.Sprintf("8999901000000000000%013d", time.Now().UnixNano()%1e13), func(string) *cluster.Peers {
		p := peers(has.ID)
		srv := httptest.NewServer(p.Handler())
		t.Cleanup(srv.Close)
		has.URL = srv.URL
		return p
	})
	dir, err := os.MkdirTemp("", "scp81")
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	cfg := *owner.m.cfg
	cfg.SocketDir = dir
	ks := owner.m.store.keys
	m := NewManager(&cfg, owner.db, ks, keystore.NewSoftwarePSKStore(ks, derive.NewService(owner.db, ks, nil, zap.NewNop()), zap.NewNop()), &recorder{}, testLogger(t))
	m.SetPeers(peers(uuid.New()))
	serve(t, m, dir)
	f := *owner
	f.m, f.dir = m, dir
	return owner, &f
}

// A card that connects to another engine than its own gets its session there.
func TestCardConnectsToAnotherEngine(t *testing.T) {
	owner, front := newFront(t)
	owner.trigger("11111111-1111-1111-1111-111111111111")
	id := uuid.MustParse(owner.cardID)
	if busy := owner.m.Busy(); len(busy) != 0 {
		t.Fatalf("busy groups before the card connects: %v", busy)
	}
	tk, _ := front.handshake(front.identity(0x40))
	c := front.connect(tk)
	r := c.mustPost("/scp81/admin", nil, nil)
	if r.status != 200 {
		t.Fatalf("first reply %d", r.status)
	}
	if busy := owner.m.Busy(); len(busy) != 1 || !busy[cardgroup.Of(id)] {
		t.Fatalf("busy groups %v", busy)
	}
	h, b := results(scp81.ContentTypeRAMResp, expanded.RAPDU{Data: mustHex("E012C00401400188"), SW: 0x9000})
	r = c.mustPost(r.header.Get("X-Admin-Next-URI"), h, b)
	h, b = results(scp81.ContentTypeRFMResp, expanded.RAPDU{SW: 0x9000}, expanded.RAPDU{Data: mustHex("080910101032547698"), SW: 0x9000})
	if r = c.mustPost(r.header.Get("X-Admin-Next-URI"), h, b); r.status != 204 {
		t.Fatalf("end %d", r.status)
	}
	ev := owner.ev.wait(t, EventSessionFinished)
	if !ev.SessionOK {
		t.Fatalf("finished %+v", ev)
	}
	// The card stays until the executor has taken the end of its session.
	if len(owner.m.Busy()) != 1 {
		t.Fatal("the card could go")
	}
	ev.Taken <- true
	for end := time.Now().Add(5 * time.Second); len(owner.m.Busy()) != 0; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the card stays")
		}
	}
	recs, err := owner.m.store.Sessions(context.Background(), SessionFilter{CardID: owner.cardID})
	must(t, err)
	if len(recs) != 1 || recs[0].Status != "completed" || *recs[0].MaxFragment != 512 {
		t.Fatalf("sessions %+v", recs)
	}
}

// A TLS failure that the other engine's terminator reports ends the session, a
// lost connection only interrupts it.
func TestTLSFailureAtAnotherEngine(t *testing.T) {
	for _, closed := range []bool{false, true} {
		owner, front := newFront(t)
		owner.m.cfg.ResumeWindow = time.Minute
		owner.trigger("11111111-1111-1111-1111-111111111111")
		tk, _ := front.handshake(front.identity(0x40))
		c := front.connect(tk)
		if r := c.mustPost("/scp81/admin", nil, nil); r.status != 200 {
			t.Fatalf("first reply %d", r.status)
		}
		if closed {
			_ = c.c.Close()
			time.Sleep(100 * time.Millisecond)
			owner.ev.mu.Lock()
			for _, ev := range owner.ev.events {
				if ev.Type == EventSessionFinished {
					t.Fatal("a lost connection ended the session")
				}
			}
			owner.ev.mu.Unlock()
		}
		if got := front.keyReq("END " + tk + " bad_record_mac\n"); got != "OK" {
			t.Fatalf("END: %q", got)
		}
		if ev := owner.ev.wait(t, EventSessionFinished); ev.SessionOK {
			t.Fatalf("finished %+v", ev)
		}
	}
}

// The owner cannot be reached: the card's connection ends, nothing else.
func TestOwnerOfTheCardIsGone(t *testing.T) {
	owner, front := newFront(t)
	owner.trigger("11111111-1111-1111-1111-111111111111")
	front.m.peers.Elsewhere(owner.cardID).URL = "http://127.0.0.1:1"
	tk, _ := front.handshake(front.identity(0x40))
	c := front.connect(tk)
	if _, err := c.post("/scp81/admin", nil, nil); err == nil {
		t.Fatal("the card got an answer")
	}
	owner.m.mu.Lock()
	defer owner.m.mu.Unlock()
	if owner.m.waiting.byCard[owner.cardID] == nil {
		t.Fatal("the session no longer waits")
	}
}
