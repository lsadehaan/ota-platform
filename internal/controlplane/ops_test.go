package controlplane_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"ota-platform/internal/controlplane"
)

func TestScriptVersions(t *testing.T) {
	e := newEnv(t)
	s := e.must(201, "POST", "/api/v1/scripts", map[string]any{"name": "read", "target_tar": "b00011", "commands": "00b0000001"}).data()
	id := s["id"].(string)
	if s["version"] != float64(1) || s["updated_by"] != "key:bootstrap" {
		t.Fatalf("created: %v", s)
	}
	u := e.must(200, "PUT", "/api/v1/scripts/"+id, map[string]any{"commands": "00b0000002\n00b0000003"}).data()
	if u["version"] != float64(2) {
		t.Fatalf("updated: %v", u)
	}
	v := e.must(200, "GET", "/api/v1/scripts/"+id+"/versions", nil).list()
	if len(v) != 2 || v[0].(map[string]any)["version"] != float64(2) || v[1].(map[string]any)["commands"] != "00b0000001" ||
		v[0].(map[string]any)["saved_by"] != "key:bootstrap" {
		t.Fatalf("versions: %v", v)
	}
}

// Old days go, except what a campaign that has not ended still needs. A
// campaign has all of its card results until the period after its end is over,
// and none after that.
func TestRetention(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	f := e.fixture("retention", 1)
	at := func(days int) time.Time { return time.Now().AddDate(0, 0, -days) }
	campaign := func(name, status string, started, ended int) string {
		id := uuid.NewString()
		e.exec(`INSERT INTO campaigns (id, name, status, started_at) VALUES (?, ?, ?, ?)`, id, name, status, at(started))
		if ended >= 0 {
			e.exec(`UPDATE campaigns SET completed_at = ? WHERE id = ?`, at(ended), id)
		}
		e.exec(`INSERT INTO campaign_commands (campaign_id, application_id, sequence, script) VALUES (?, ?, 1, '\x00')`, id, f.appID)
		e.exec(`INSERT INTO campaign_targets (campaign_id, card_id) VALUES (?, ?)`, id, f.cardIDs[0])
		e.exec(`INSERT INTO campaign_totals (campaign_id, card_group, failed) VALUES (?, card_group(?), 1)`, id, f.cardIDs[0])
		return id
	}
	state := func(campaign string, days int) {
		e.exec(`INSERT INTO card_states (campaign_id, card_group, card_id, transition_seq, updated_at, status, current_step)
			VALUES (?, card_group(?), ?, ?, ?, 'failed', 1)`, campaign, f.cardIDs[0], f.cardIDs[0], 1000-days, at(days))
		e.exec(`INSERT INTO message_events (message_id, sent_at, event_at, event, card_id, campaign_id)
			VALUES (gen_random_uuid(), ?, now(), 0, ?, ?)`, at(days), f.cardIDs[0], campaign)
	}
	old := campaign("old", "completed_with_errors", 60, 50)
	long := campaign("long", "completed_with_errors", 58, 20)
	open := campaign("open", "paused", 40, -1)
	state(old, 60)
	state(old, 50)
	state(long, 57)
	state(long, 21)
	state(open, 39)
	rows := func() [2]int64 {
		return [2]int64{e.count("SELECT count(*) FROM message_events"), e.count("SELECT count(*) FROM card_states")}
	}
	expect := func(what string, want [2]int64) {
		t.Helper()
		if err := controlplane.ApplyRetention(ctx, e.db, zap.NewNop()); err != nil {
			t.Fatal(err)
		}
		if got := rows(); got != want {
			t.Fatalf("%s: %v rows, want %v", what, got, want)
		}
	}
	put := func(status int, body map[string]any) resp {
		t.Helper()
		return e.must(status, "PUT", "/api/v1/settings", body)
	}
	get := func(id string) map[string]any {
		t.Helper()
		return e.must(200, "GET", "/api/v1/campaigns/"+id, nil).data()
	}
	expect("keep everything", [2]int64{5, 5})
	put(200, map[string]any{"message_retention_days": 30}) // the paused campaign started 40 days ago
	expect("messages of 30 days", [2]int64{2, 5})
	if v := get(old); v["messages_deleted_before"] == nil || v["card_results_deleted"] != false || v["card_results_until"] != nil {
		t.Fatalf("messages gone, results kept: %v", v)
	}
	if v := get(open); v["messages_deleted_before"] != nil {
		t.Fatalf("the paused campaign lost messages: %v", v)
	}

	// Nothing is old enough: no question. The long campaign ended 20 days ago,
	// so its first results stay as well.
	put(200, map[string]any{"card_state_retention_days": 55})
	expect("results of 55 days", [2]int64{2, 5})
	if v := get(old); v["card_results_until"] == nil {
		t.Fatalf("no end: %v", v)
	}

	// The old campaign ended 50 days ago. The long one holds what is from
	// its start on, but the old one is deleted as a whole.
	r := put(409, map[string]any{"card_state_retention_days": 45})
	if r.Body["campaigns"] != float64(1) || !strings.Contains(string(r.Raw), "those of 1 campaign") {
		t.Fatalf("warning: %s", r.Raw)
	}
	if n := e.count("SELECT card_state_retention_days FROM engine_settings"); n != 55 {
		t.Fatalf("%d days without a confirmation", n)
	}
	put(422, map[string]any{"card_state_retention_days": 45, "delete_card_results": "yes"})
	e.exec("UPDATE engine_settings SET card_state_retention_days = 45, card_state_retention_from = now() + INTERVAL '1 day'")
	expect("the week after an upgrade", [2]int64{2, 5})
	e.exec("UPDATE engine_settings SET card_state_retention_days = 55, card_state_retention_from = NULL")
	put(200, map[string]any{"card_state_retention_days": 45, "delete_card_results": true})
	hold := e.db.Begin() // a retry or an export
	if err := hold.Exec("SELECT pg_advisory_xact_lock_shared(74211)").Error; err != nil {
		t.Fatal(err)
	}
	state(old, 60)
	expect("while someone reads card results", [2]int64{3, 5})
	hold.Rollback()
	expect("results of 45 days", [2]int64{2, 4})
	if n := e.count("SELECT count(*) FROM audit_events WHERE action = 'card_results.delete' AND summary LIKE 'Card results of 1 campaign from before%'"); n != 1 {
		t.Fatalf("%d audit events of the deletion", n)
	}
	if v := get(old); v["card_results_deleted"] != true || v["card_results_until"] != nil || v["stats"].(map[string]any)["failed"] != float64(1) {
		t.Fatalf("deleted: %v", v)
	}
	e.must(410, "GET", "/api/v1/campaigns/"+old+"/cards", nil)
	e.must(410, "GET", "/api/v1/campaigns/"+old+"/results.csv", nil)
	e.must(410, "POST", "/api/v1/campaigns/"+old+"/retry-failed", nil)
	if n := e.must(200, "GET", "/api/v1/campaigns/"+long+"/cards", nil).Body["total"]; n != float64(1) {
		t.Fatalf("%v cards of the long campaign", n)
	}
	for path, want := range map[string]int{"": 1, "?page=2": 0, "?status=failed": 1, "?status=failed&page=2": 0, "?status=unknown": 0} {
		r := e.must(200, "GET", "/api/v1/campaigns/"+long+"/cards"+path, nil)
		total := float64(1)
		if strings.Contains(path, "unknown") {
			total = 0
		}
		if len(r.list()) != want || r.Body["total"] != total {
			t.Errorf("cards%s: %d of %v, want %d of %v", path, len(r.list()), r.Body["total"], want, total)
		}
	}
	if csv := e.must(200, "GET", "/api/v1/campaigns/"+long+"/results.csv", nil).Raw; strings.Count(string(csv), "\n") != 2 {
		t.Errorf("export: %s", csv)
	}

	// A campaign that runs or is paused keeps its states whatever its age, and
	// so does one that is retried.
	put(409, map[string]any{"card_state_retention_days": 10})
	e.must(200, "POST", "/api/v1/campaigns/"+long+"/retry-failed", nil)
	put(200, map[string]any{"card_state_retention_days": 1})
	expect("long runs again", [2]int64{2, 5}) // one more state: pending
	e.exec("UPDATE campaigns SET status = 'aborted', completed_at = ? WHERE id IN (?, ?)", at(15), open, long)
	put(200, map[string]any{"card_state_retention_days": 2, "delete_card_results": true})
	if got := rows(); got[1] != 1 {
		t.Fatalf("no open campaign: %v rows", got)
	}
}
