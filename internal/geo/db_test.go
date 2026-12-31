package geo

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap/zaptest"

	"ota-platform/internal/msgid"
	"ota-platform/internal/testdb"
)

func TestMain(m *testing.M) { os.Exit(testdb.Main(m)) }

func sqlDB(t *testing.T) *sql.DB {
	t.Helper()
	d, err := testdb.DB(t).DB()
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// turnOn and turnOff switch the globe as the settings do.
func turnOn(t *testing.T, db *sql.DB)  { t.Helper(); switchGlobe(t, db, true) }
func turnOff(t *testing.T, db *sql.DB) { t.Helper(); switchGlobe(t, db, false) }

func switchGlobe(t *testing.T, db *sql.DB, on bool) {
	t.Helper()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec("UPDATE engine_settings SET campaign_globe = $1", on); err != nil {
		t.Fatal(err)
	}
	if on {
		err = TurnOn(context.Background(), tx)
	} else {
		err = TurnOff(context.Background(), tx)
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func mustExec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// The projector follows card states and serving switches into the per-SIM
// rows and the running totals, and places SIMs again after a table import.
func TestProjector(t *testing.T) {
	db := sqlDB(t)
	ctx := context.Background()
	svc := NewService(db, zaptest.NewLogger(t))
	turnOn(t, db)
	defer turnOff(t, db)

	profile, camp := uuid.NewString(), uuid.NewString()
	mustExec(t, db, "INSERT INTO profiles (id, name) VALUES ($1, 'Card type X')", profile)
	mustExec(t, db, "INSERT INTO campaigns (id, name, status) VALUES ($1, 'globe test', 'running')", camp)
	cards := make([]string, 4)
	for i := range cards {
		cards[i] = uuid.NewString()
		mustExec(t, db, "INSERT INTO cards (id, iccid, imsi, msisdn, profile_id) VALUES ($1, $2, $3, $4, $5)",
			cards[i], fmt.Sprintf("89000000000000000%02d", i), fmt.Sprintf("0010100000000%02d", i), fmt.Sprintf("99900000%02d", i), profile)
	}
	state := func(card string, seq int, status, lastError, por string) {
		t.Helper()
		var p any
		if por != "" {
			p = por
		}
		mustExec(t, db, `INSERT INTO card_states (card_group, card_id, campaign_id, status, transition_seq, last_error, por, updated_at)
			VALUES (card_group($1), $1, $2, $3, $4, $5, $6, now())`, card, camp, status, seq, lastError, p)
	}
	step := func() {
		t.Helper()
		if _, err := svc.Projector().Step(ctx); err != nil {
			t.Fatal(err)
		}
	}
	totals := func() (Counts, Counts) {
		t.Helper()
		loc, unloc, _, err := svc.store.Totals(ctx, Real, camp)
		if err != nil {
			t.Fatal(err)
		}
		return loc, unloc
	}

	// The operator's tables: one switch in a region, one radio cell.
	if _, err := svc.ImportSwitches(ctx, strings.NewReader("gt_prefix,name,region,lat,lon\n99971,MSC 1,North,10,20\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ImportCells(ctx, strings.NewReader("radio,mcc,net,area,cell,unit,lon,lat\nGSM,1,1,4660,22136,,21.5,10.5\n")); err != nil {
		t.Fatal(err)
	}

	for _, c := range cards {
		state(c, 1, "pending", "", "")
	}
	step()
	loc, unloc := totals()
	if unloc[NotStarted] != 4 || loc.Total() != 0 {
		t.Fatalf("after start: located %v unlocated %v", loc, unloc)
	}

	// Card 0: delivered via switch 99971..., then completed.
	msg := msgid.New()
	mustExec(t, db, `INSERT INTO message_events (message_id, sent_at, event_at, event, campaign_id, card_id, direction, status)
		VALUES ($1, message_time($1), now(), 0, $2, $3, 'MT', 'sent')`, msg, camp, cards[0])
	state(cards[0], 2, "awaiting_dlr", "", "")
	mustExec(t, db, `INSERT INTO message_events (message_id, sent_at, event_at, event, campaign_id, card_id, serving_node)
		VALUES ($1, message_time($1), now(), 3, $2, $3, '9997100001')`, msg, camp, cards[0])
	state(cards[0], 3, "completed", "", `{"ok":true}`)
	// Card 1: the PoR carries its radio cell (GSM 001-01 LAC 0x1234 CI 0x5678) and refuses.
	state(cards[1], 2, "failed", "", `{"ok":false,"response_data_hex":"130700f11012345678"}`)
	// Card 2: not delivered, no location. Card 3 stays pending.
	state(cards[2], 2, "failed", "not delivered (UNDELIV)", "")
	step()

	loc, unloc = totals()
	if loc[Done] != 1 || loc[Refused] != 1 || unloc[NotDelivered] != 1 || unloc[NotStarted] != 1 {
		t.Fatalf("located %v unlocated %v", loc, unloc)
	}
	var lb, lb1 int
	var region, cardType string
	if err := db.QueryRow("SELECT located_by, region, card_type FROM campaign_card_geo WHERE campaign_id = $1 AND card_id = $2", camp, cards[0]).
		Scan(&lb, &region, &cardType); err != nil || Located(lb) != LocatedSwitch || region != "North" || cardType != "Card type X" {
		t.Fatalf("card 0: %d %q %q %v", lb, region, cardType, err)
	}
	if err := db.QueryRow("SELECT located_by FROM campaign_card_geo WHERE campaign_id = $1 AND card_id = $2", camp, cards[1]).Scan(&lb1); err != nil || Located(lb1) != LocatedCell {
		t.Fatalf("card 1 located by %d: %v", lb1, err)
	}
	var lastSwitch string
	if err := db.QueryRow("SELECT switch_gt FROM card_locations WHERE card_id = $1", cards[0]).Scan(&lastSwitch); err != nil || lastSwitch != "9997100001" {
		t.Fatalf("card_locations: %q %v", lastSwitch, err)
	}

	// The cell rollups add up to the located totals at every level.
	for _, l := range Levels {
		cells, _, err := svc.store.Cells(ctx, Real, camp, l, nil, 0, MaxCells)
		if err != nil {
			t.Fatal(err)
		}
		var sum Counts
		for _, c := range cells {
			sum.Add(c.Counts)
		}
		if sum != loc {
			t.Fatalf("level %d cells %v, located %v", l, sum, loc)
		}
	}
	// Incremental read: nothing changed after the cursor.
	sum, err := svc.Summary(ctx, Real, camp)
	if err != nil {
		t.Fatal(err)
	}
	if res, err := svc.Cells(ctx, Real, camp, CellsRequest{Level: 6, Radius: 90, Since: sum.Cursor}); err != nil || len(res.Cells) != 0 {
		t.Fatalf("since cursor: %v %v", res, err)
	}

	// A new switch table moves card 0 and the totals follow.
	if _, err := svc.ImportSwitches(ctx, strings.NewReader("gt,name,region,lat,lon\n99971,MSC 1,South,-30,-50\n")); err != nil {
		t.Fatal(err)
	}
	step()
	if err := db.QueryRow("SELECT region FROM campaign_card_geo WHERE campaign_id = $1 AND card_id = $2", camp, cards[0]).Scan(&region); err != nil || region != "South" {
		t.Fatalf("after the import: %q %v", region, err)
	}
	regions, err := svc.store.Regions(ctx, Real, camp)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range regions {
		if r.Region == "North" && r.Counts.Total() != 0 {
			t.Errorf("North still counts %v", r.Counts)
		}
	}
	if res, err := svc.Cells(ctx, Real, camp, CellsRequest{Level: 6, Radius: 90, Since: sum.Cursor}); err != nil || len(res.Cells) != 2 {
		t.Fatalf("changed cells after the move: %d %v", len(res.Cells), err)
	}

	// A file with errors changes nothing.
	res, err := svc.ImportSwitches(ctx, strings.NewReader("gt_prefix,name,region,lat,lon\n12a,X,Y,1,2\n"))
	if !errors.Is(err, ErrImport) || res.ErrorCount != 1 {
		t.Fatalf("bad file: %+v %v", res, err)
	}
	if n := svc.Switches().Len(); n != 1 {
		t.Fatalf("switches after a bad file: %d", n)
	}

	// SIM list of card 1's cell.
	sims, total, err := svc.CellSIMs(ctx, Real, camp, Parent(LeafCell(10.5, 21.5), 12), nil, 0, 10)
	if err != nil || total != 1 || sims[0].Outcome != "refused" || sims[0].RadioCell != "1-1-4660-22136" {
		t.Fatalf("cell SIMs: %+v %d %v", sims, total, err)
	}
}

// A small simulation generates, advances to the end and never touches the
// tables of real campaigns.
func TestSimulation(t *testing.T) {
	db := sqlDB(t)
	ctx := context.Background()
	svc := NewService(db, zaptest.NewLogger(t))
	sim := svc.Simulator()
	var realRows int64
	_ = db.QueryRow("SELECT count(*) FROM campaign_card_geo").Scan(&realRows)

	spec := SimSpec{Name: "test", SIMs: 20000, RatePerSec: 5000, StartPercent: 50,
		Issues: []IssueSpec{{Lat: 35.68, Lon: 139.69, RadiusKm: 80, Outcome: "refused", Rate: 0.5}}}
	if err := spec.Validate(); err != nil {
		t.Fatal(err)
	}
	s, err := sim.Create(ctx, spec, "test")
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		if s, err = sim.Get(ctx, s.ID); err != nil {
			t.Fatal(err)
		}
		if s.Status != "generating" || time.Now().After(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if s.Status != "running" || s.Sent != 10000 {
		t.Fatalf("after generation: %+v", s)
	}
	for i := 0; i < 40 && s.Status == "running"; i++ {
		running, err := sim.running(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range running {
			if r.ID == s.ID {
				sim.mu.Lock()
				sim.lastTick[s.ID] = time.Now().Add(-5 * time.Second)
				sim.mu.Unlock()
				if err := sim.tick(ctx, r); err != nil {
					t.Fatal(err)
				}
			}
		}
		if s, err = sim.Get(ctx, s.ID); err != nil {
			t.Fatal(err)
		}
	}
	if s.Status != "completed" || s.Settled != 20000 {
		t.Fatalf("after the run: %+v", s)
	}
	sum, err := svc.Summary(ctx, Simulated, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !sum.Simulated || sum.SIMs != 20000 || sum.Settled != 20000 || sum.Totals[NotStarted]+sum.Totals[Waiting] != 0 {
		t.Fatalf("summary %+v", sum)
	}
	var stored Counts
	rows, err := db.Query("SELECT outcome, count(*) FROM simulation_sims WHERE campaign_id = $1 GROUP BY outcome", s.ID)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var o Outcome
		var n int64
		_ = rows.Scan(&o, &n)
		stored[o] = n
	}
	_ = rows.Close()
	if stored != sum.Totals {
		t.Fatalf("running totals %v, SIM rows %v", sum.Totals, stored)
	}
	issues, err := svc.Issues(ctx, Simulated, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(issues.Issues) == 0 || issues.Issues[0].Outcome != "refused" ||
		distanceKm(issues.Issues[0].Lat, issues.Issues[0].Lon, 35.68, 139.69) > 100 {
		t.Fatalf("issues %+v", issues.Issues)
	}
	var after int64
	_ = db.QueryRow("SELECT count(*) FROM campaign_card_geo").Scan(&after)
	if after != realRows {
		t.Fatal("the simulation wrote to the tables of real campaigns")
	}
	if err := sim.Delete(ctx, s.ID); err != nil {
		t.Fatal(err)
	}
	var left int64
	_ = db.QueryRow("SELECT count(*) FROM simulation_sims WHERE campaign_id = $1", s.ID).Scan(&left)
	if left != 0 {
		t.Fatalf("%d SIM rows left after delete", left)
	}
}

// Off, changed card states queue nothing; turning the globe on queues every
// card of every campaign again, so the projector rebuilds the totals, and the
// service follows the stored switch.
func TestSwitch(t *testing.T) {
	db := sqlDB(t)
	ctx := context.Background()
	svc := NewService(db, zaptest.NewLogger(t))
	queued := func() int {
		t.Helper()
		var n int
		if err := db.QueryRow("SELECT count(*) FROM campaign_geo_queue").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	profile, camp := uuid.NewString(), uuid.NewString()
	mustExec(t, db, "INSERT INTO profiles (id, name) VALUES ($1, 'Card type S')", profile)
	mustExec(t, db, "INSERT INTO campaigns (id, name, status) VALUES ($1, 'switch test', 'running')", camp)
	for i := range 3 {
		card := uuid.NewString()
		mustExec(t, db, "INSERT INTO cards (id, iccid, imsi, msisdn, profile_id) VALUES ($1, $2, $3, $4, $5)",
			card, fmt.Sprintf("89000000000000009%02d", i), fmt.Sprintf("0010100000009%02d", i), fmt.Sprintf("99900009%02d", i), profile)
		mustExec(t, db, "INSERT INTO campaign_targets (campaign_id, card_id) VALUES ($1, $2)", camp, card)
		for seq := 1; seq <= 2; seq++ {
			mustExec(t, db, `INSERT INTO card_states (card_group, card_id, campaign_id, status, transition_seq, updated_at)
				VALUES (card_group($1), $1, $2, $3, $4, now())`, card, camp, []string{"pending", "completed"}[seq-1], seq)
		}
	}
	if n := queued(); n != 0 {
		t.Fatalf("globe off: %d cards queued", n)
	}

	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	go svc.Run(runCtx)
	waitFor := func(want bool) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); svc.Enabled() != want; {
			if time.Now().After(deadline) {
				t.Fatalf("the service did not follow the switch to %v", want)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	waitFor(false)

	turnOn(t, db)
	svc.Changed(true)
	waitFor(true)
	// The running projector works the rebuilt queue off.
	for deadline := time.Now().Add(10 * time.Second); ; {
		loc, unloc, _, err := svc.store.Totals(ctx, Real, camp)
		if err != nil {
			t.Fatal(err)
		}
		if unloc[Done] == 3 && loc.Total() == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("rebuilt totals: located %v unlocated %v", loc, unloc)
		}
		time.Sleep(50 * time.Millisecond)
	}

	turnOff(t, db)
	svc.Changed(false)
	waitFor(false)
	mustExec(t, db, `INSERT INTO card_states (card_group, card_id, campaign_id, status, transition_seq, updated_at)
		SELECT card_group, card_id, campaign_id, 'pending', 3, now() FROM card_states WHERE campaign_id = $1 LIMIT 1`, camp)
	if n := queued(); n != 0 {
		t.Fatalf("globe off again: %d cards queued", n)
	}
}

// The projector and the switch-on read only the days of the campaign.
func TestProjectionIsBounded(t *testing.T) {
	db := sqlDB(t)
	old, camp, card := uuid.NewString(), uuid.NewString(), uuid.NewString()
	mustExec(t, db, `INSERT INTO campaigns (id, name, status, started_at) VALUES ($1, 'old', 'completed', now() - INTERVAL '41 days'), ($2, 'new', 'running', now())`, old, camp)
	testdb.History(t, testdb.DB(t), old, card, 40)
	mustExec(t, db, `INSERT INTO card_states (card_group, card_id, campaign_id, status, transition_seq, updated_at) VALUES (card_group($1), $1, $2, 'pending', 0, now())`, card, camp)
	since := time.Now().Add(-time.Hour)
	cards := "{" + card + "}"
	for _, q := range []string{newestStates, newestSwitches} {
		q = strings.NewReplacer("$1", "'"+camp+"'", "$2", "'"+cards+"'", "$3", "'"+since.Format(time.RFC3339)+"'::timestamptz").Replace(q)
		testdb.Bounded(t, testdb.DB(t), 2, q)
	}
	testdb.Bounded(t, testdb.DB(t), 0, queueAll)

	// A card that was deleted since is no target any more, but still counts.
	mustExec(t, db, "INSERT INTO campaign_totals (campaign_id, card_group, completed) VALUES ($1, card_group($2), 1)", old, card)
	mustExec(t, db, queueAll)
	var queued int
	if err := db.QueryRow("SELECT count(*) FROM campaign_geo_queue WHERE campaign_id = $1 AND card_id = $2", old, card).Scan(&queued); err != nil || queued != 1 {
		t.Errorf("a deleted card is queued %d times (%v), want once", queued, err)
	}
	mustExec(t, db, "TRUNCATE campaign_geo_queue")
}
