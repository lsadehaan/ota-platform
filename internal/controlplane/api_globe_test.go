package controlplane_test

import (
	"compress/gzip"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"ota-platform/internal/geo"
)

func TestGlobeAPI(t *testing.T) {
	e := newEnv(t)
	camp := uuid.NewString()
	if err := e.db.Exec(`INSERT INTO campaigns (id, name, status) VALUES (?, 'Applet update', 'draft')`, camp).Error; err != nil {
		t.Fatal(err)
	}
	if r := e.admin("GET", "/api/v1/campaigns/"+camp+"/globe", nil); r.Status != http.StatusConflict {
		t.Fatalf("globe without the service: %d %s", r.Status, r.Raw)
	}
	sqlDB, err := e.db.DB()
	if err != nil {
		t.Fatal(err)
	}
	e.api.SetGeo(geo.NewService(sqlDB, zap.NewNop()))
	e.db.Exec(`TRUNCATE simulations, location_switches, location_cells CASCADE`)

	readKey := e.must(201, "POST", "/api/v1/keys", map[string]any{"name": "reader", "role": "viewer"}).data()["key"].(string)

	// Off by default: every globe request says so, and only an admin may turn it on.
	triggers := func() int {
		var n int
		e.db.Raw(`SELECT count(*) FROM pg_trigger WHERE tgname IN ('card_execution_states_geo', 'message_history_geo')`).Scan(&n)
		return n
	}
	if e.must(200, "GET", "/api/v1/settings", nil).data()["campaign_globe"] != false || triggers() != 0 {
		t.Fatal("the globe is not off by default")
	}
	off := e.request("GET", "/api/v1/campaigns/"+camp+"/globe", readKey, nil)
	if off.Status != http.StatusConflict || off.Body["campaign_globe"] != "off" || off.Body["can_turn_on"] != false {
		t.Fatalf("globe off, viewer: %d %s", off.Status, off.Raw)
	}
	if r := e.admin("GET", "/api/v1/simulations", nil); r.Status != http.StatusConflict || r.Body["can_turn_on"] != true {
		t.Fatalf("globe off, admin: %d %s", r.Status, r.Raw)
	}
	if r := e.request("PUT", "/api/v1/settings", readKey, map[string]any{"campaign_globe": true}); r.Status != http.StatusForbidden {
		t.Fatalf("viewer turns the globe on: %d", r.Status)
	}
	e.must(422, "PUT", "/api/v1/settings", map[string]any{"campaign_globe": "yes"})
	if s := e.must(200, "PUT", "/api/v1/settings", map[string]any{"campaign_globe": true}).data(); s["campaign_globe"] != true || triggers() != 2 {
		t.Fatalf("turned on: %v, %d triggers", s, triggers())
	}
	var audited int
	e.db.Raw(`SELECT count(*) FROM audit_events WHERE object_id = 'engine' AND summary LIKE '%campaign globe off → on%'`).Scan(&audited)
	if audited != 1 {
		t.Fatal("turning the globe on is not in the audit trail")
	}
	defer func() {
		e.must(200, "PUT", "/api/v1/settings", map[string]any{"campaign_globe": false})
		if triggers() != 0 || e.admin("GET", "/api/v1/campaigns/"+camp+"/globe", nil).Status != http.StatusConflict {
			t.Error("turning the globe off left its triggers or its API")
		}
	}()

	// A real campaign.
	sum := e.must(200, "GET", "/api/v1/campaigns/"+camp+"/globe", nil).data()
	if sum["simulated"] != false || sum["campaign"].(map[string]any)["name"] != "Applet update" || sum["max_cells"].(float64) != 20000 {
		t.Fatalf("summary %v", sum)
	}
	e.must(404, "GET", "/api/v1/campaigns/"+uuid.NewString()+"/globe", nil)
	e.must(400, "GET", "/api/v1/campaigns/"+camp+"/globe/cells?level=7", nil)
	e.must(400, "GET", "/api/v1/campaigns/"+camp+"/globe/cells?lat=91", nil)
	e.must(400, "GET", "/api/v1/campaigns/"+camp+"/globe/cells/nope/sims", nil)
	if cells := e.must(200, "GET", "/api/v1/campaigns/"+camp+"/globe/cells?level=4", nil).data(); len(cells["cells"].([]any)) != 0 {
		t.Fatalf("cells of an empty campaign: %v", cells)
	}
	e.must(200, "GET", "/api/v1/campaigns/"+camp+"/globe/issues", nil)

	// Simulations need operate; a bad one is 422.
	spec := map[string]any{"name": "small", "sims": 3000, "rate_per_sec": 1000, "start_percent": 100}
	if r := e.request("POST", "/api/v1/simulations", readKey, spec); r.Status != http.StatusForbidden {
		t.Fatalf("read key creates a simulation: %d", r.Status)
	}
	e.must(422, "POST", "/api/v1/simulations", map[string]any{"name": "x", "sims": 0})
	e.must(422, "POST", "/api/v1/simulations", map[string]any{"name": "x", "sims": 10,
		"issues": []any{map[string]any{"lat": 0, "lon": 0, "radius_km": 10, "outcome": "done", "rate": 0.5}}})
	sim := e.must(201, "POST", "/api/v1/simulations", spec).data()
	id := sim["id"].(string)
	if sim["simulated"] != true {
		t.Fatalf("simulation %v", sim)
	}
	deadline := time.Now().Add(30 * time.Second)
	for sim["status"] == "generating" && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
		sim = e.must(200, "GET", "/api/v1/simulations/"+id, nil).data()
	}
	if sim["status"] != "running" {
		t.Fatalf("after generation: %v", sim)
	}
	if list := e.must(200, "GET", "/api/v1/simulations", nil).list(); len(list) != 1 {
		t.Fatalf("simulations: %v", list)
	}
	sum = e.must(200, "GET", "/api/v1/simulations/"+id+"/globe", nil).data()
	if sum["simulated"] != true || sum["sims"].(float64) != 3000 || sum["simulation"].(map[string]any)["id"] != id {
		t.Fatalf("simulation summary %v", sum)
	}

	// Cells: compressed when asked, the same content either way.
	plain := e.request("GET", "/api/v1/simulations/"+id+"/globe/cells?level=4", readKey, nil)
	cells := plain.data()["cells"].([]any)
	if plain.Status != 200 || len(cells) == 0 || plain.data()["level"].(float64) != 4 {
		t.Fatalf("cells: %d %s", plain.Status, plain.Raw)
	}
	req := httptest.NewRequest("GET", "/api/v1/simulations/"+id+"/globe/cells?level=4", nil)
	req.Header.Set("Authorization", "Bearer "+readKey)
	req.Header.Set("Accept-Encoding", "gzip")
	w := httptest.NewRecorder()
	e.router.ServeHTTP(w, req)
	if w.Header().Get("Content-Encoding") != "gzip" {
		t.Fatal("no gzip")
	}
	zr, err := gzip.NewReader(w.Body)
	if err != nil {
		t.Fatal(err)
	}
	var zipped map[string]any
	if err := json.NewDecoder(zr).Decode(&zipped); err != nil || len(zipped["data"].(map[string]any)["cells"].([]any)) != len(cells) {
		t.Fatalf("gzip body: %v", err)
	}
	cursor := plain.data()["cursor"].(float64)
	if r := e.must(200, "GET", "/api/v1/simulations/"+id+"/globe/cells?level=4&since="+jsonNum(cursor), nil).data(); len(r["cells"].([]any)) != 0 {
		t.Fatalf("since the cursor: %v", r)
	}
	// The SIMs of the first cell.
	token := cells[0].([]any)[0].(string)
	sims := e.must(200, "GET", "/api/v1/simulations/"+id+"/globe/cells/"+token+"/sims?page_size=5", nil)
	if sims.Body["total"].(float64) == 0 || len(sims.list()) == 0 || sims.list()[0].(map[string]any)["id"] == "" {
		t.Fatalf("cell SIMs: %s", sims.Raw)
	}
	e.must(400, "GET", "/api/v1/simulations/"+id+"/globe/cells/"+token+"/sims?outcome=bad", nil)

	// Pause, issue, resume, delete.
	e.must(200, "POST", "/api/v1/simulations/"+id+"/pause", nil)
	e.must(409, "POST", "/api/v1/simulations/"+id+"/pause", nil)
	e.must(200, "POST", "/api/v1/simulations/"+id+"/issues",
		map[string]any{"lat": 48.85, "lon": 2.35, "radius_km": 40, "outcome": "no_reply", "rate": 0.3})
	e.must(200, "POST", "/api/v1/simulations/"+id+"/resume", nil)
	e.must(200, "DELETE", "/api/v1/simulations/"+id, nil)
	e.must(404, "GET", "/api/v1/simulations/"+id, nil)

	// Location tables: admin uploads, a bad file stores nothing.
	if r := e.upload("/api/v1/locations/switches", readKey, "s.csv", "gt,name,region,lat,lon\n5511,A,R,1,2\n"); r.Status != http.StatusForbidden {
		t.Fatalf("read key uploads: %d", r.Status)
	}
	if r := e.upload("/api/v1/locations/switches", bootstrapKey, "s.csv", "gt,name,region,lat,lon\n5511,A,R,1,2\n"); r.Status != 200 || r.data()["rows"].(float64) != 1 {
		t.Fatalf("switches: %d %s", r.Status, r.Raw)
	}
	r := e.upload("/api/v1/locations/cells", bootstrapKey, "c.csv", "mcc,mnc,area,cell,lat,lon\n724,5,1,2,95,0\n")
	if r.Status != http.StatusUnprocessableEntity || r.Body["error_count"].(float64) != 1 {
		t.Fatalf("bad cells: %d %s", r.Status, r.Raw)
	}
	if r := e.upload("/api/v1/locations/cells", bootstrapKey, "c.csv", "no header"); r.Status != http.StatusUnprocessableEntity {
		t.Fatalf("no header: %d %s", r.Status, r.Raw)
	}
	tables := e.must(200, "GET", "/api/v1/locations", nil).data()
	if tables["switches"].(float64) != 1 || tables["cells"].(float64) != 0 {
		t.Fatalf("tables %v", tables)
	}
	if list := e.must(200, "GET", "/api/v1/locations/switches", nil).list(); len(list) != 1 {
		t.Fatalf("switch rows %v", list)
	}
}

func jsonNum(f float64) string {
	b, _ := json.Marshal(int64(f))
	return string(b)
}
