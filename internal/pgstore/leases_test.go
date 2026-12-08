package pgstore

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"ota-platform/internal/executor"
)

// The lease tests need a migrated Postgres:
//
//	OTA_TEST_DATABASE_URL=postgres://user:pass@host:5432/db?sslmode=disable
//
// They create their own rows (random ids) and remove them afterwards.
func testDB(t *testing.T) *gorm.DB {
	dsn := os.Getenv("OTA_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("OTA_TEST_DATABASE_URL not set")
	}
	d, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

type leaseFixture struct {
	t       *testing.T
	db      *gorm.DB
	profile string
	cards   []string
	camps   []string
	seq     map[string]int
}

func newLeaseFixture(t *testing.T) *leaseFixture {
	f := &leaseFixture{t: t, db: testDB(t), profile: uuid.NewString(), seq: map[string]int{}}
	f.exec(`INSERT INTO profiles (id, name) VALUES (?, ?)`, f.profile, "lease-test-"+f.profile[:8])
	t.Cleanup(func() {
		for _, c := range f.camps {
			f.db.Exec(`DELETE FROM card_execution_states WHERE campaign_id = ?`, c)
			f.db.Exec(`DELETE FROM campaigns WHERE id = ?`, c)
		}
		for _, c := range f.cards {
			f.db.Exec(`DELETE FROM card_leases WHERE card_id = ?`, c)
			f.db.Exec(`DELETE FROM cards WHERE id = ?`, c)
		}
		f.db.Exec(`DELETE FROM profiles WHERE id = ?`, f.profile)
	})
	return f
}

func (f *leaseFixture) exec(sql string, args ...interface{}) {
	f.t.Helper()
	if err := f.db.Exec(sql, args...).Error; err != nil {
		f.t.Fatal(err)
	}
}

func (f *leaseFixture) card() string {
	id := uuid.NewString()
	f.exec(`INSERT INTO cards (id, iccid, imsi, msisdn, profile_id, enc_key, auth_key) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		id, "test-"+id[:8], "001010000000000", "test-"+id[:8], f.profile, []byte{0}, []byte{0})
	f.cards = append(f.cards, id)
	return id
}

func (f *leaseFixture) campaign(status string, started time.Time) string {
	id := uuid.NewString()
	f.exec(`INSERT INTO campaigns (id, name, status, started_at) VALUES (?, ?, ?, ?)`, id, "lease-test", status, started)
	f.camps = append(f.camps, id)
	return id
}

func (f *leaseFixture) state(campaign, card, status string, age time.Duration) {
	k := campaign + card
	f.seq[k]++
	var msg interface{}
	if status == "awaiting_dlr" || status == "awaiting_mo" {
		msg = uuid.NewString()
	}
	f.exec(`INSERT INTO card_execution_states (card_id, campaign_id, status, current_step, retry_count, last_msg_id, transition_seq, updated_at)
		VALUES (?, ?, ?, 1, 0, ?, ?, ?)`, card, campaign, status, msg, f.seq[k], time.Now().Add(-age))
}

func (f *leaseFixture) setStatus(campaign, status string) {
	f.exec(`UPDATE campaigns SET status = ? WHERE id = ?`, status, campaign)
}

func TestLeaseOneCampaignPerCard(t *testing.T) {
	f := newLeaseFixture(t)
	ctx := context.Background()
	s := NewLeaseStore(f.db)
	card := f.card()
	a := f.campaign("running", time.Now().Add(-2*time.Minute))
	b := f.campaign("running", time.Now().Add(-time.Minute))
	f.state(a, card, "pending", 0)
	f.state(b, card, "pending", 0)

	if ok, _, err := s.Acquire(ctx, card, a); err != nil || !ok {
		t.Fatalf("A acquire: %v %v", ok, err)
	}
	f.state(a, card, "awaiting_dlr", 0)
	if ok, holder, err := s.Acquire(ctx, card, b); err != nil || ok || holder != a {
		t.Fatalf("B acquire: ok=%v holder=%s err=%v", ok, holder, err)
	}
	// Re-acquire by the holder is fine (resend).
	if ok, _, _ := s.Acquire(ctx, card, a); !ok {
		t.Fatal("A re-acquire refused")
	}
	f.state(b, card, "queued", 0)
	if q, _ := s.NextQueued(ctx, card); q == nil || q.CampaignID != b {
		t.Fatalf("next queued: %+v", q)
	}
	// While A works on the card nothing is ready.
	if ready, _ := s.ReadyQueued(ctx); containsCard(ready, card) {
		t.Fatal("queued card ready while A holds it")
	}

	f.state(a, card, "completed", 0)
	if err := s.Release(ctx, card, a); err != nil {
		t.Fatal(err)
	}
	if ready, _ := s.ReadyQueued(ctx); !containsCard(ready, card) {
		t.Fatal("queued card not ready after release")
	}
	if ok, _, _ := s.Acquire(ctx, card, b); !ok {
		t.Fatal("B could not take the free card")
	}
}

// A free card goes to the campaign that started first.
func TestLeaseStartOrder(t *testing.T) {
	f := newLeaseFixture(t)
	ctx := context.Background()
	s := NewLeaseStore(f.db)
	card := f.card()
	a := f.campaign("running", time.Now().Add(-2*time.Minute))
	b := f.campaign("running", time.Now().Add(-time.Minute))
	f.state(a, card, "pending", 0)
	f.state(b, card, "pending", 0)
	if ok, holder, _ := s.Acquire(ctx, card, b); ok || holder != a {
		t.Fatalf("B took the card before A: ok=%v holder=%s", ok, holder)
	}
	if ok, _, _ := s.Acquire(ctx, card, a); !ok {
		t.Fatal("A could not take the card")
	}
	f.state(a, card, "awaiting_dlr", 0)
	f.state(a, card, "completed", 0)
	_ = s.Release(ctx, card, a)
	if ok, _, _ := s.Acquire(ctx, card, b); !ok {
		t.Fatal("B could not take the card after A")
	}
}

// A lease whose campaign stopped working on the card is taken over.
func TestLeaseStaleTakeover(t *testing.T) {
	f := newLeaseFixture(t)
	ctx := context.Background()
	s := NewLeaseStore(f.db)
	card := f.card()
	a := f.campaign("running", time.Now().Add(-2*time.Minute))
	b := f.campaign("running", time.Now().Add(-time.Minute))
	f.state(a, card, "awaiting_mo", 0)
	if ok, _, _ := s.Acquire(ctx, card, a); !ok {
		t.Fatal("A acquire")
	}
	// Paused with an answer due: still A's.
	f.setStatus(a, "paused")
	if ok, _, _ := s.Acquire(ctx, card, b); ok {
		t.Fatal("B took the card while A waits for the PoR")
	}
	// Aborted: stale.
	f.setStatus(a, "aborted")
	f.state(b, card, "queued", 0)
	if ready, _ := s.ReadyQueued(ctx); !containsCard(ready, card) {
		t.Fatal("card held by an aborted campaign not ready")
	}
	if ok, _, _ := s.Acquire(ctx, card, b); !ok {
		t.Fatal("B could not take over the stale lease")
	}
	if h, _ := s.Holder(ctx, card); h != b {
		t.Fatalf("holder %s", h)
	}
}

func TestOverdue(t *testing.T) {
	f := newLeaseFixture(t)
	ctx := context.Background()
	s := NewLeaseStore(f.db)
	c1, c2, c3 := f.card(), f.card(), f.card()
	a := f.campaign("running", time.Now())
	f.state(a, c1, "awaiting_dlr", 5*time.Minute) // overdue
	f.state(a, c2, "awaiting_mo", 10*time.Second) // not yet
	f.state(a, c3, "pending", 5*time.Minute)      // not waiting
	rows, err := s.Overdue(ctx, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range rows {
		if r.CampaignID == a {
			got = append(got, r.CardID)
			if r.MsgID == "" || r.Status != "awaiting_dlr" {
				t.Fatalf("row %+v", r)
			}
		}
	}
	if len(got) != 1 || got[0] != c1 {
		t.Fatalf("overdue %v, want [%s]", got, c1)
	}
}

func containsCard(rows []executor.QueuedCard, card string) bool {
	for _, r := range rows {
		if r.CardID == card {
			return true
		}
	}
	return false
}
