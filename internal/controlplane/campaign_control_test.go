package controlplane_test

import (
	"encoding/csv"
	"strings"
	"testing"
	"time"

	"ota-platform/internal/pipeline"
)

func TestCampaignThrottleAndSchedule(t *testing.T) {
	e := newEnv(t)
	throttle := pipeline.NewThrottle()
	e.api.SetThrottle(throttle)
	f := e.fixture("ctl", 2)
	camp := e.must(201, "POST", "/api/v1/campaigns", map[string]any{
		"name": "ctl", "commands": []any{map[string]any{"application_id": f.appID, "script_hex": "00b0000001"}},
		"card_ids": f.cardIDs,
	}).data()
	id := camp["id"].(string)
	path := "/api/v1/campaigns/" + id

	// Throttle: bounds, set, clear.
	for _, bad := range []any{0, 10001, "fast"} {
		if r := e.admin("PUT", path+"/throttle", map[string]any{"throttle_sms_per_sec": bad}); r.Status != 422 && r.Status != 400 {
			t.Fatalf("throttle %v: %d", bad, r.Status)
		}
	}
	if got := e.must(200, "PUT", path+"/throttle", map[string]any{"throttle_sms_per_sec": 5}).data()["throttle_sms_per_sec"]; got != float64(5) {
		t.Fatalf("throttle set: %v", got)
	}
	// The running engine's throttle takes the new rate at once.
	for range 3 {
		throttle.Reserve(id, 1, 0)
	}
	if throttle.Queued() == 0 {
		t.Fatal("throttle not applied to the engine")
	}
	if got := e.must(200, "PUT", path+"/throttle", map[string]any{"throttle_sms_per_sec": nil}).data()["throttle_sms_per_sec"]; got != nil {
		t.Fatalf("throttle cleared: %v", got)
	}
	if n := e.count("SELECT count(*) FROM audit_events WHERE action = 'campaign.throttle' AND object_id = ? AND outcome = 'ok'", id); n != 2 {
		t.Fatalf("throttle audit events: %d", n)
	}

	// Schedule: past refused, future schedules, null cancels.
	if r := e.admin("PUT", path+"/schedule", map[string]any{"scheduled_at": time.Now().Add(-time.Minute)}); r.Status != 422 {
		t.Fatalf("past schedule: %d", r.Status)
	}
	at := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
	s := e.must(200, "PUT", path+"/schedule", map[string]any{"scheduled_at": at}).data()
	if s["status"] != "scheduled" || s["scheduled_at"] != at.Format(time.RFC3339) {
		t.Fatalf("scheduled: %v", s)
	}
	s = e.must(200, "PUT", path+"/schedule", map[string]any{"scheduled_at": nil}).data()
	if s["status"] != "draft" || s["scheduled_at"] != nil {
		t.Fatalf("cancelled: %v", s)
	}

	// Once running, the schedule is fixed but the throttle still changes.
	e.must(200, "POST", path+"/start", nil)
	if r := e.admin("PUT", path+"/schedule", map[string]any{"scheduled_at": at}); r.Status != 409 {
		t.Fatalf("schedule of a running campaign: %d", r.Status)
	}
	e.must(200, "PUT", path+"/throttle", map[string]any{"throttle_sms_per_sec": 20})

	// Viewers cannot change either.
	viewer := e.must(201, "POST", "/api/v1/keys", map[string]any{"name": "v", "role": "viewer"}).data()["key"].(string)
	if r := e.request("PUT", path+"/throttle", viewer, map[string]any{"throttle_sms_per_sec": 1}); r.Status != 403 {
		t.Fatalf("viewer throttle: %d", r.Status)
	}
}

func TestCampaignResultsExport(t *testing.T) {
	e := newEnv(t)
	f := e.fixture("exp", 3)
	camp := e.must(201, "POST", "/api/v1/campaigns", map[string]any{
		"name": "Export run 1", "commands": []any{map[string]any{"application_id": f.appID, "script_hex": "00b0000001"}},
		"card_ids": f.cardIDs, "start": true,
	}).data()
	id := camp["id"].(string)
	r := e.admin("GET", "/api/v1/campaigns/"+id+"/results.csv", nil)
	if r.Status != 200 {
		t.Fatalf("export: %d %s", r.Status, r.Raw)
	}
	rows, err := csv.NewReader(strings.NewReader(string(r.Raw))).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 4 || rows[0][0] != "iccid" || rows[0][3] != "result" {
		t.Fatalf("export rows: %v", rows)
	}
	for _, row := range rows[1:] {
		if row[3] != "pending" || row[5] != "1" {
			t.Fatalf("row: %v", row)
		}
	}
	if n := e.count("SELECT count(*) FROM audit_events WHERE action = 'campaign.export' AND object_id = ?", id); n != 1 {
		t.Fatalf("export audit events: %d", n)
	}
}
