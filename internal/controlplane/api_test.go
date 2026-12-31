package controlplane_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"

	"ota-platform/internal/msgid"
	"ota-platform/internal/testdb"
)

func TestAuthAndRoles(t *testing.T) {
	e := newEnv(t)

	if r := e.request("GET", "/api/v1/me", "", nil); r.Status != http.StatusUnauthorized {
		t.Fatalf("no key: %d", r.Status)
	}
	if r := e.request("GET", "/api/v1/me", "otap_unknown", nil); r.Status != http.StatusUnauthorized {
		t.Fatalf("unknown key: %d", r.Status)
	}
	me := e.must(200, "GET", "/api/v1/me", nil).data()
	if me["id"] != "bootstrap" || me["name"] != "bootstrap" || me["role"] != "admin" || me["kind"] != "key" {
		t.Fatalf("bootstrap me: %v", me)
	}

	created := e.must(201, "POST", "/api/v1/keys", map[string]any{"name": "reader", "role": "viewer"}).data()
	readKey := created["key"].(string)
	if !strings.HasPrefix(readKey, "otap_") || len(readKey) != 5+43 || created["prefix"] != readKey[:8] {
		t.Fatalf("created key: %v", created)
	}
	if r := e.admin("POST", "/api/v1/keys", map[string]any{"name": "reader", "role": "viewer"}); r.Status != http.StatusConflict {
		t.Fatalf("duplicate key name: %d", r.Status)
	}
	if r := e.admin("POST", "/api/v1/keys", map[string]any{"name": "x", "role": "root"}); r.Status != http.StatusUnprocessableEntity {
		t.Fatalf("bad role: %d", r.Status)
	}
	if n := e.count("SELECT count(*) FROM api_keys WHERE key_hash = sha256(?::bytea)", readKey); n != 1 {
		t.Fatalf("stored hash: %d", n)
	}
	opKey := e.must(201, "POST", "/api/v1/keys", map[string]any{"name": "operator", "role": "operator"}).data()["key"].(string)

	if r := e.request("GET", "/api/v1/me", readKey, nil); r.Status != 200 || r.data()["role"] != "viewer" || r.data()["name"] != "reader" {
		t.Fatalf("read key me: %d %s", r.Status, r.Raw)
	}
	if r := e.request("GET", "/api/v1/cards", readKey, nil); r.Status != 200 {
		t.Fatalf("read GET cards: %d", r.Status)
	}
	if r := e.request("POST", "/api/v1/cards", readKey, map[string]any{}); r.Status != http.StatusForbidden {
		t.Fatalf("read POST cards: %d", r.Status)
	}
	if r := e.request("GET", "/api/v1/keys", readKey, nil); r.Status != http.StatusForbidden {
		t.Fatalf("read GET keys: %d", r.Status)
	}
	if r := e.request("POST", "/api/v1/cards", opKey, map[string]any{}); r.Status != http.StatusUnprocessableEntity {
		t.Fatalf("operate POST cards (invalid body): %d %s", r.Status, r.Raw)
	}
	if r := e.request("POST", "/api/v1/profiles", opKey, map[string]any{}); r.Status != http.StatusForbidden {
		t.Fatalf("operate POST profiles: %d", r.Status)
	}
	if r := e.request("GET", "/api/v1/debug/queues", opKey, nil); r.Status != http.StatusForbidden {
		t.Fatalf("operate debug: %d", r.Status)
	}
	if n := e.count("SELECT count(*) FROM api_keys WHERE name = 'reader' AND last_used_at IS NOT NULL"); n != 1 {
		t.Fatal("last_used_at not set")
	}

	keys := e.must(200, "GET", "/api/v1/keys", nil)
	if keys.Body["total"].(float64) != 2 {
		t.Fatalf("keys list: %s", keys.Raw)
	}
	for _, k := range keys.list() {
		if _, ok := k.(map[string]any)["key"]; ok {
			t.Fatal("list shows the key")
		}
	}

	revoked := e.must(200, "DELETE", "/api/v1/keys/"+created["id"].(string), nil).data()
	if revoked["revoked_at"] == nil {
		t.Fatalf("revoke: %v", revoked)
	}
	if r := e.request("GET", "/api/v1/me", readKey, nil); r.Status != http.StatusUnauthorized {
		t.Fatalf("revoked key: %d", r.Status)
	}
	if r := e.admin("DELETE", "/api/v1/keys/"+uuid.NewString(), nil); r.Status != http.StatusNotFound {
		t.Fatalf("revoke unknown: %d", r.Status)
	}

	// WebSocket with ?token=.
	srv := httptest.NewServer(e.router)
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
	if _, res, err := websocket.DefaultDialer.Dial(wsURL+"?token=wrong", nil); err == nil || res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("ws bad token: %v", err)
	}
	conn, _, err := websocket.DefaultDialer.Dial(wsURL+"?token="+opKey, nil)
	if err != nil {
		t.Fatalf("ws: %v", err)
	}
	_ = conn.Close()
}

func TestProfileValidation(t *testing.T) {
	e := newEnv(t)
	base := func() map[string]any {
		return map[string]any{"name": "p1", "pid": 127, "dcs": 246, "buffer_size": 140, "max_concat_sms": 1}
	}
	app := labApplication("B0 00 11")
	body := base()
	body["applications"] = []any{app}
	p := e.must(201, "POST", "/api/v1/profiles", body).data()
	apps := p["applications"].([]any)
	if len(apps) != 1 || apps[0].(map[string]any)["tar"] != "b00011" || p["card_count"].(float64) != 0 {
		t.Fatalf("profile: %v", p)
	}
	pid := p["id"].(string)

	if r := e.admin("POST", "/api/v1/profiles", base()); r.Status != http.StatusConflict {
		t.Fatalf("duplicate name: %d", r.Status)
	}
	for field, value := range map[string]any{"pid": 300, "dcs": -1, "max_concat_sms": 0} {
		b := base()
		b["name"] = "p-" + field
		b[field] = value
		if r := e.admin("POST", "/api/v1/profiles", b); r.Status != http.StatusUnprocessableEntity {
			t.Fatalf("%s=%v: %d", field, value, r.Status)
		}
	}
	for field, value := range map[string]any{
		"tar": "b0001", "kic_algo": "RSA", "kic_mode": "AES_CMAC", "kid_mode": "AES_CBC",
		"counter_mode": "COUNTER_REPLAY_OR_CHECK", "por_protocol": "USSD", "por_cert_mode": "DS",
	} {
		a := labApplication("b00012")
		a[field] = value
		if r := e.admin("POST", "/api/v1/profiles/"+pid+"/applications", a); r.Status != http.StatusUnprocessableEntity {
			t.Fatalf("application %s=%v: %d %s", field, value, r.Status, r.Raw)
		}
	}
	// SPI rules of TS 102 225 5.1.1 to 5.1.3.1.
	for name, change := range map[string]map[string]any{
		"AES without a counter":             {"counter_mode": "NO_COUNTER"},
		"AES with counter, no replay check": {"counter_mode": "COUNTER_NO_REPLAY"},
		"PoR CC without a command CC":       {"certification_mode": "RC", "por_ciphered": false},
		"ciphered PoR, plain command":       {"ciphered": false},
		"ciphered PoR without a CC":         {"certification_mode": "NO_SECURITY", "por_cert_mode": "NO_SECURITY"},
	} {
		a := labApplication("b00012")
		for k, v := range change {
			a[k] = v
		}
		if r := e.admin("POST", "/api/v1/profiles/"+pid+"/applications", a); r.Status != http.StatusUnprocessableEntity {
			t.Fatalf("application with %s: %d %s", name, r.Status, r.Raw)
		}
	}
	if r := e.admin("POST", "/api/v1/profiles/"+pid+"/applications", labApplication("B00011")); r.Status != http.StatusConflict {
		t.Fatalf("duplicate TAR: %d", r.Status)
	}
	a2 := e.must(201, "POST", "/api/v1/profiles/"+pid+"/applications", labApplication("b00012")).data()
	if r := e.admin("PUT", "/api/v1/profiles/"+pid+"/applications/"+a2["id"].(string), map[string]any{"tar": "b00011"}); r.Status != http.StatusConflict {
		t.Fatalf("update to duplicate TAR: %d", r.Status)
	}
	plain := labApplication("b00013")
	plain["ciphered"], plain["por_ciphered"] = false, false
	a3 := e.must(201, "POST", "/api/v1/profiles/"+pid+"/applications", plain).data()
	if a3["ciphered"] != false {
		t.Fatalf("plain application: %v", a3)
	}
	e.must(200, "DELETE", "/api/v1/profiles/"+pid+"/applications/"+a3["id"].(string), nil)
	upd := e.must(200, "PUT", "/api/v1/profiles/"+pid+"/applications/"+a2["id"].(string), map[string]any{"name": "second"}).data()
	if upd["name"] != "second" || upd["tar"] != "b00012" || upd["kic_keyset_id"] != nil {
		t.Fatalf("update application: %v", upd)
	}
	dup := base()
	dup["name"] = "p2"
	dup["applications"] = []any{labApplication("b00011"), labApplication("B00011")}
	if r := e.admin("POST", "/api/v1/profiles", dup); r.Status != http.StatusConflict {
		t.Fatalf("duplicate TAR in body: %d", r.Status)
	}
	e.must(201, "POST", "/api/v1/profiles", map[string]any{"name": "p2", "pid": 0, "dcs": 0, "buffer_size": 140, "max_concat_sms": 1})
	if r := e.admin("PUT", "/api/v1/profiles/"+pid, map[string]any{"name": "p2"}); r.Status != http.StatusConflict {
		t.Fatalf("rename to duplicate: %d", r.Status)
	}

	list := e.must(200, "GET", "/api/v1/profiles?search=p1", nil)
	if list.Body["total"].(float64) != 1 || len(list.list()[0].(map[string]any)["applications"].([]any)) != 2 {
		t.Fatalf("list: %s", list.Raw)
	}
	presets := e.must(200, "GET", "/api/v1/presets", nil).list()
	lab := presets[0].(map[string]any)
	prof, papp := lab["profile"].(map[string]any), lab["application"].(map[string]any)
	if lab["id"] != "lab-onomondo" || prof["pid"].(float64) != 127 || prof["dcs"].(float64) != 246 ||
		papp["tar"] != "b00011" || papp["kic_keyset_id"] != nil || len(presets) != 2 ||
		presets[1].(map[string]any)["application"].(map[string]any)["tar"] != "b00012" {
		t.Fatalf("presets: %v", presets)
	}

	e.must(201, "POST", "/api/v1/cards", e.cardBody(pid, 1, "x"))
	if r := e.admin("DELETE", "/api/v1/profiles/"+pid, nil); r.Status != http.StatusConflict {
		t.Fatalf("delete used profile: %d", r.Status)
	}
}

func TestCardValidation(t *testing.T) {
	e := newEnv(t)
	f := e.fixture("cards", 0)
	ok := e.cardBody(f.profileID, 1, "c")
	for field, value := range map[string]any{
		"iccid": "8988211234", "imsi": "12345", "msisdn": "+31612345678",
		"kic": "1122334455667788", "kid": "zz", "status": "lost", "profile_id": uuid.NewString(),
	} {
		b := e.cardBody(f.profileID, 1, "c")
		b[field] = value
		if r := e.admin("POST", "/api/v1/cards", b); r.Status != http.StatusUnprocessableEntity {
			t.Fatalf("%s=%v: %d %s", field, value, r.Status, r.Raw)
		}
	}
	ok["iccid"] = "8988211000000000001f"
	card := e.must(201, "POST", "/api/v1/cards", ok).data()
	if card["iccid"] != "8988211000000000001F" || card["profile_name"] != "cards" || card["busy_campaign_id"] != nil || card["status"] != "active" {
		t.Fatalf("card: %v", card)
	}
	if _, ok := card["kic"]; ok {
		t.Fatal("keys returned")
	}

	sameICCID := e.cardBody(f.profileID, 2, "c")
	sameICCID["iccid"] = ok["iccid"]
	if r := e.admin("POST", "/api/v1/cards", sameICCID); r.Status != http.StatusConflict || !strings.Contains(r.errText(), "ICCID") {
		t.Fatalf("duplicate ICCID: %d %s", r.Status, r.Raw)
	}
	sameMSISDN := e.cardBody(f.profileID, 3, "c")
	sameMSISDN["msisdn"] = ok["msisdn"]
	if r := e.admin("POST", "/api/v1/cards", sameMSISDN); r.Status != http.StatusConflict || !strings.Contains(r.errText(), "MSISDN") {
		t.Fatalf("duplicate MSISDN: %d %s", r.Status, r.Raw)
	}
	e.must(201, "POST", "/api/v1/cards", e.cardBody(f.profileID, 4, "c")) // same IMSI is fine

	id := card["id"].(string)
	upd := e.must(200, "PUT", "/api/v1/cards/"+id, map[string]any{"msisdn": "31600000001", "status": "inactive"}).data()
	if upd["msisdn"] != "31600000001" || upd["status"] != "inactive" {
		t.Fatalf("update: %v", upd)
	}
	if r := e.admin("PUT", "/api/v1/cards/"+id, map[string]any{"kid": "00"}); r.Status != http.StatusUnprocessableEntity {
		t.Fatalf("bad key update: %d", r.Status)
	}
	list := e.must(200, "GET", "/api/v1/cards?q=600000001&profile_id="+f.profileID, nil)
	if list.Body["total"].(float64) != 1 {
		t.Fatalf("search: %s", list.Raw)
	}
	counters := e.must(200, "GET", "/api/v1/cards/"+id+"/counters", nil).list()
	if len(counters) != 1 || counters[0].(map[string]any)["tar"] != "b00011" || counters[0].(map[string]any)["counter"].(float64) != 0 {
		t.Fatalf("counters: %v", counters)
	}

	// Import: one new, one duplicate (skipped), two bad lines.
	csv := "iccid,imsi,msisdn,profile_name,kic,kid\n" +
		"898821100000000009,001010000000009,31600000009,cards," + strings.Repeat("ab", 16) + "," + strings.Repeat("cd", 16) + "\n" +
		"8988211000000000001F,001010000000001,31699999999,cards," + strings.Repeat("ab", 16) + "," + strings.Repeat("cd", 16) + "\n" +
		"898821100000000010,001010000000010,31600000010,nope," + strings.Repeat("ab", 16) + "," + strings.Repeat("cd", 16) + "\n" +
		"898821100000000011,001010000000011,31600000011,cards,abcd," + strings.Repeat("cd", 16) + "\n"
	dry := e.uploadForm("/api/v1/cards/import", bootstrapKey, "cards.csv", csv, map[string]string{"dry_run": "true"}).data()
	if dry["created"].(float64) != 1 || dry["skipped"].(float64) != 1 || dry["errors"].(float64) != 2 || len(dry["preview"].([]any)) != 2 {
		t.Fatalf("dry run: %v", dry)
	}
	if n := e.count("SELECT count(*) FROM cards WHERE iccid = '898821100000000009'"); n != 0 {
		t.Fatal("the dry run stored a card")
	}
	imp := e.upload("/api/v1/cards/import", bootstrapKey, "cards.csv", csv)
	d := imp.data()
	if imp.Status != 200 || d["created"].(float64) != 1 || d["skipped"].(float64) != 1 || d["errors"].(float64) != 2 || len(d["details"].([]any)) != 2 {
		t.Fatalf("import: %d %s", imp.Status, imp.Raw)
	}

	// Card group shape.
	g := e.must(201, "POST", "/api/v1/card-groups", map[string]any{"name": "lab"}).data()
	gid := g["id"].(string)
	if r := e.admin("POST", "/api/v1/card-groups", map[string]any{"name": "lab"}); r.Status != http.StatusConflict {
		t.Fatalf("duplicate group: %d", r.Status)
	}
	e.must(200, "POST", "/api/v1/card-groups/"+gid+"/members", map[string]any{"card_ids": []string{id}})
	gd := e.must(200, "GET", "/api/v1/card-groups/"+gid, nil).data()
	if gd["member_count"].(float64) != 1 || len(gd["members"].([]any)) != 1 || gd["members"].([]any)[0].(map[string]any)["iccid"] != card["iccid"] {
		t.Fatalf("group: %v", gd)
	}

	// Delete: 409 while a running campaign targets the card.
	c := e.must(201, "POST", "/api/v1/campaigns", map[string]any{
		"name": "busy", "template": map[string]any{"id": "rfm_update_fplmn", "params": map[string]any{"plmns": []string{"00102"}}},
		"application_id": f.appID, "card_ids": []string{id}, "start": true,
	}).data()
	if r := e.admin("DELETE", "/api/v1/cards/"+id, nil); r.Status != http.StatusConflict {
		t.Fatalf("delete busy card: %d", r.Status)
	}
	if got := e.must(200, "GET", "/api/v1/cards/"+id, nil).data()["busy_campaign_id"]; got != nil {
		t.Fatalf("busy before the first SMS: %v", got)
	}
	e.exec(`INSERT INTO card_states (card_group, card_id, campaign_id, status, current_step, retry_count, transition_seq, updated_at)
		VALUES (card_group(?), ?, ?, 'awaiting_dlr', 1, 0, 1, now())`, id, id, c["id"])
	testdb.Totals(t, e.db, c["id"].(string))
	if got := e.must(200, "GET", "/api/v1/cards/"+id, nil).data()["busy_campaign_id"]; got != c["id"] {
		t.Fatalf("busy_campaign_id: %v", got)
	}
	e.must(200, "POST", "/api/v1/campaigns/"+c["id"].(string)+"/abort", nil)
	if got := e.must(200, "GET", "/api/v1/cards/"+id, nil).data()["busy_campaign_id"]; got != nil {
		t.Fatalf("busy after the abort: %v", got)
	}
	e.must(200, "DELETE", "/api/v1/cards/"+id, nil)
	if r := e.admin("GET", "/api/v1/cards/"+id, nil); r.Status != http.StatusNotFound {
		t.Fatalf("deleted card: %d", r.Status)
	}
}

const fplmnScript = "00a4000c026f7b00d600000c00f120ffffffffffffffffff"

func TestTemplateCampaign(t *testing.T) {
	e := newEnv(t)
	f := e.fixture("tmpl", 2)

	build := e.must(200, "POST", "/api/v1/templates/rfm_update_fplmn/build", map[string]any{"params": map[string]any{"plmns": []string{"00102"}}}).data()
	if build["script_hex"] != fplmnScript || len(build["apdus"].([]any)) != 2 {
		t.Fatalf("build: %v", build)
	}
	if r := e.admin("POST", "/api/v1/templates/nope/build", map[string]any{"params": map[string]any{}}); r.Status != http.StatusNotFound {
		t.Fatalf("unknown template: %d", r.Status)
	}
	if r := e.admin("POST", "/api/v1/templates/rfm_update_fplmn/build", map[string]any{"params": map[string]any{"plmns": []string{"0010"}}}); r.Status != http.StatusUnprocessableEntity {
		t.Fatalf("bad plmn: %d", r.Status)
	}
	if r := e.admin("POST", "/api/v1/templates/ram_install_applet/build", map[string]any{"params": map[string]any{}}); r.Status != http.StatusUnprocessableEntity {
		t.Fatalf("unavailable: %d", r.Status)
	}
	tmpls := e.must(200, "GET", "/api/v1/templates", nil).list()
	if len(tmpls) == 0 || len(e.must(200, "GET", "/api/v1/files", nil).list()) == 0 {
		t.Fatal("templates/files empty")
	}

	body := map[string]any{
		"name":           "Forbid 001-02",
		"template":       map[string]any{"id": "rfm_update_fplmn", "params": map[string]any{"plmns": []string{"00102"}}},
		"application_id": f.appID,
		"card_ids":       f.cardIDs[:1],
		"profile_ids":    []string{f.profileID},
		"max_attempts":   2,
		"start":          false,
	}
	camp := e.must(201, "POST", "/api/v1/campaigns", body).data()
	cmds := camp["commands"].([]any)
	cmd := cmds[0].(map[string]any)
	params := camp["template_params"].(map[string]any)
	if camp["status"] != "draft" || camp["campaign_type"] != "rfm" || camp["template_id"] != "rfm_update_fplmn" ||
		len(cmds) != 1 || cmd["script_hex"] != fplmnScript || cmd["tar"] != "b00011" || cmd["expect_response"] != true ||
		cmd["sequence"].(float64) != 1 || camp["created_by"] != "key:bootstrap" || camp["summary"] == "" ||
		camp["max_attempts"].(float64) != 2 || params["plmns"].([]any)[0] != "00102" || camp["throttle_sms_per_sec"] != nil {
		t.Fatalf("campaign: %v", camp)
	}
	if camp["stats"].(map[string]any)["total"].(float64) != 0 {
		t.Fatalf("draft stats: %v", camp["stats"])
	}
	if n := e.count("SELECT count(*) FROM campaign_targets WHERE campaign_id = ?", camp["id"]); n != 2 {
		t.Fatalf("targets (union): %d", n)
	}

	// Raw commands.
	raw := e.must(201, "POST", "/api/v1/campaigns", map[string]any{
		"name":     "raw",
		"commands": []any{map[string]any{"application_id": f.appID, "script_hex": "00A4 000C 026F 7B", "expect_response": false}, map[string]any{"application_id": f.appID, "script_hex": "00b0000001"}},
		"card_ids": f.cardIDs,
	}).data()
	if raw["campaign_type"] != "script" || raw["summary"] != "2 commands" || raw["template_id"] != nil ||
		raw["commands"].([]any)[0].(map[string]any)["script_hex"] != "00a4000c026f7b" {
		t.Fatalf("raw campaign: %v", raw)
	}
	for i, want := range []bool{false, true} { // true is the default
		if got := raw["commands"].([]any)[i].(map[string]any)["expect_response"]; got != want {
			t.Fatalf("command %d: expect_response %v", i+1, got)
		}
	}

	// Validation.
	other := e.fixture("other", 1)
	bad := []map[string]any{
		{"name": "", "commands": []any{map[string]any{"application_id": f.appID, "script_hex": "00"}}, "card_ids": f.cardIDs},
		{"name": "no targets", "commands": []any{map[string]any{"application_id": f.appID, "script_hex": "00"}}},
		{"name": "attempts", "max_attempts": 11, "commands": []any{map[string]any{"application_id": f.appID, "script_hex": "00"}}, "card_ids": f.cardIDs},
		{"name": "no app", "template": body["template"], "card_ids": f.cardIDs},
		{"name": "bad plmn", "template": map[string]any{"id": "rfm_update_fplmn", "params": map[string]any{"plmns": []string{"1"}}}, "application_id": f.appID, "card_ids": f.cardIDs},
		{"name": "both", "template": body["template"], "application_id": f.appID, "commands": []any{map[string]any{"application_id": f.appID, "script_hex": "00"}}, "card_ids": f.cardIDs},
		{"name": "unknown card", "commands": []any{map[string]any{"application_id": f.appID, "script_hex": "00"}}, "card_ids": []string{uuid.NewString()}},
	}
	for _, b := range bad {
		if r := e.admin("POST", "/api/v1/campaigns", b); r.Status != http.StatusUnprocessableEntity {
			t.Fatalf("%v: %d %s", b["name"], r.Status, r.Raw)
		}
	}
	mixed := map[string]any{"name": "mixed", "template": body["template"], "application_id": f.appID,
		"card_ids": []string{f.cardIDs[0], other.cardIDs[0]}}
	r := e.admin("POST", "/api/v1/campaigns", mixed)
	if r.Status != http.StatusUnprocessableEntity || !strings.Contains(r.errText(), "Card 89882") {
		t.Fatalf("card without the application: %d %s", r.Status, r.Raw)
	}
	if n := e.count("SELECT count(*) FROM campaigns"); n != 2 {
		t.Fatalf("failed creates left campaigns: %d", n)
	}
}

func TestCampaignLifecycle(t *testing.T) {
	e := newEnv(t)
	f := e.fixture("life", 3)
	camp := e.must(201, "POST", "/api/v1/campaigns", map[string]any{
		"name": "life", "commands": []any{map[string]any{"application_id": f.appID, "script_hex": "00b0000001"}},
		"card_ids": f.cardIDs,
	}).data()
	id := camp["id"].(string)
	path := "/api/v1/campaigns/" + id

	for _, action := range []string{"pause", "resume", "retry-failed"} {
		if r := e.admin("POST", path+"/"+action, nil); r.Status != http.StatusConflict {
			t.Fatalf("%s on draft: %d", action, r.Status)
		}
	}
	if r := e.admin("POST", "/api/v1/campaigns/"+uuid.NewString()+"/start", nil); r.Status != http.StatusNotFound {
		t.Fatalf("start unknown: %d", r.Status)
	}
	started := e.must(200, "POST", path+"/start", nil).data()
	stats := started["stats"].(map[string]any)
	if started["status"] != "running" || started["started_at"] == nil || stats["total"].(float64) != 3 || stats["pending"].(float64) != 3 {
		t.Fatalf("started: %v", started)
	}
	if n := e.count("SELECT count(*) FROM card_states WHERE campaign_id = ? AND transition_seq = 0 AND status = 'pending' AND current_step = 1", id); n != 3 {
		t.Fatalf("initial states: %d", n)
	}
	workRev := func() int64 { return e.count("SELECT work_rev FROM campaigns WHERE id = ?", id) }
	if n := workRev(); n != 1 {
		t.Fatalf("work_rev after the start: %d", n)
	}
	if r := e.admin("POST", path+"/start", nil); r.Status != http.StatusConflict {
		t.Fatalf("start twice: %d", r.Status)
	}
	if r := e.admin("POST", path+"/resume", nil); r.Status != http.StatusConflict {
		t.Fatalf("resume running: %d", r.Status)
	}
	if got := e.must(200, "POST", path+"/pause", nil).data()["status"]; got != "paused" {
		t.Fatalf("pause: %v", got)
	}
	if r := e.admin("POST", path+"/pause", nil); r.Status != http.StatusConflict {
		t.Fatalf("pause twice: %d", r.Status)
	}
	// The engine has the cards in memory: resume gives it no new ones.
	e.exec(`INSERT INTO card_states (card_group, card_id, campaign_id, status, current_step, retry_count, transition_seq, updated_at)
		VALUES (card_group(?), ?, ?, 'awaiting_por', 1, 0, 1, now())`, f.cardIDs[0], f.cardIDs[0], id)
	testdb.Totals(t, e.db, id)
	if got := e.must(200, "POST", path+"/resume", nil).data()["status"]; got != "running" {
		t.Fatalf("resume: %v", got)
	}
	if n := workRev(); n != 1 {
		t.Fatalf("work_rev after resume: %d", n)
	}
	aborted := e.must(200, "POST", path+"/abort", nil).data()
	if aborted["status"] != "aborted" || aborted["completed_at"] == nil || aborted["stats"].(map[string]any)["skipped"].(float64) != 3 {
		t.Fatalf("abort: %v", aborted)
	}
	for _, action := range []string{"abort", "start", "pause", "resume", "retry-failed"} {
		if r := e.admin("POST", path+"/"+action, nil); r.Status != http.StatusConflict {
			t.Fatalf("%s after abort: %d", action, r.Status)
		}
	}
	cards := e.must(200, "GET", path+"/cards?status=skipped", nil)
	first := cards.list()[0].(map[string]any)
	if cards.Body["total"].(float64) != 3 || first["last_error"] != "aborted" || first["status"] != "skipped" {
		t.Fatalf("aborted cards: %s", cards.Raw)
	}

	// Scheduled: a future time keeps the campaign scheduled (even with start),
	// the scheduler starts it once the time has come.
	at := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	sched := e.must(201, "POST", "/api/v1/campaigns", map[string]any{
		"name": "later", "commands": []any{map[string]any{"application_id": f.appID, "script_hex": "00b0000001"}},
		"card_ids": f.cardIDs, "scheduled_at": at, "start": true,
	}).data()
	if sched["status"] != "scheduled" || sched["scheduled_at"] != at {
		t.Fatalf("scheduled: %v", sched)
	}
	e.exec("UPDATE campaigns SET scheduled_at = now() - interval '1 second' WHERE id = ?", sched["id"])
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	e.svc.RunScheduler(ctx)
	cancel()
	if got := e.must(200, "GET", "/api/v1/campaigns/"+sched["id"].(string), nil).data()["status"]; got != "running" {
		t.Fatalf("scheduler: %v", got)
	}

	// Start immediately.
	now := e.must(201, "POST", "/api/v1/campaigns", map[string]any{
		"name": "now", "commands": []any{map[string]any{"application_id": f.appID, "script_hex": "00b0000001"}},
		"card_ids": f.cardIDs[:1], "start": true, "throttle_sms_per_sec": 5,
	}).data()
	if now["status"] != "running" || now["throttle_sms_per_sec"].(float64) != 5 {
		t.Fatalf("start: true: %v", now)
	}
	list := e.must(200, "GET", "/api/v1/campaigns?status=running", nil)
	if list.Body["total"].(float64) != 2 {
		t.Fatalf("list running: %s", list.Raw)
	}
	if _, ok := list.list()[0].(map[string]any)["commands"]; ok {
		t.Fatal("list includes commands")
	}
}

func TestCampaignCardsAndMessages(t *testing.T) {
	e := newEnv(t)
	f := e.fixture("por", 4)
	camp := e.must(201, "POST", "/api/v1/campaigns", map[string]any{
		"name": "por", "template": map[string]any{"id": "rfm_read_file", "params": map[string]any{"fid": "6f7b"}},
		"application_id": f.appID, "card_ids": f.cardIDs, "start": true,
	}).data()
	id := camp["id"].(string)

	mt, mo := uuid.MustParse(msgid.New()), uuid.MustParse(msgid.New())
	por := `{"status_code": 0, "status_text": "PoR OK", "ok": true, "authenticated": true, "tar": "B00011",
		"counter": "000000000A", "commands_executed": 2, "last_sw": "9000", "response_data_hex": "00F120FFFFFF", "transport": "deliver_report"}`
	event := func(columns, values string, msg uuid.UUID, args ...any) {
		t.Helper()
		e.exec(`INSERT INTO message_events (message_id, sent_at, campaign_id, card_id, event_at, `+columns+`)
			VALUES (?, message_time(?), ?, ?, clock_timestamp(), `+values+`)`, append([]any{msg, msg, id, f.cardIDs[0]}, args...)...)
	}
	event("event, direction, status, raw_payload, secured_payload, counter_hex, msisdn",
		`0, 'MT', 'sent', '\xAABB'::bytea, '\x0270'::bytea, '000000000A', '88200000001'`, mt)
	event("event, part, parts, status, smpp_message_id", "1, 1, 1, 'submitted', 'smsc-1'", mt)
	event("event, dlr_status, deliver_report", `3, 'DELIVRD', '\x0001'::bytea`, mt)
	event("event, status, error_code, mo_id, por", "4, 'processed', '', ?, ?::jsonb", mt, mo, por)
	event("event, direction, status, raw_payload, mt_id, transport, por", `0, 'MO', 'received', '\x027100'::bytea, ?, 'deliver_report', ?::jsonb`, mo, mt, por)
	state := `INSERT INTO card_states (card_group, card_id, campaign_id, status, current_step, retry_count, last_msg_id, last_error, transition_seq, updated_at)
		VALUES (card_group(?), ?, ?, ?, 1, ?, ?, ?, ?, now())`
	e.exec(state, f.cardIDs[0], f.cardIDs[0], id, "awaiting_por", 1, mt, "", 1)
	e.exec(state, f.cardIDs[0], f.cardIDs[0], id, "completed", 1, mt, "", 2)
	e.exec(state, f.cardIDs[1], f.cardIDs[1], id, "failed", 2, uuid.New(), "DLR UNDELIV", 1)
	e.exec(state, f.cardIDs[2], f.cardIDs[2], id, "queued", 0, nil, "", 1)
	e.exec(state, f.cardIDs[3], f.cardIDs[3], id, "awaiting_dlr", 0, uuid.New(), "", 1)
	testdb.Totals(t, e.db, id)

	got := e.must(200, "GET", "/api/v1/campaigns/"+id, nil).data()["stats"].(map[string]any)
	want := map[string]float64{"total": 4, "pending": 0, "queued": 1, "in_progress": 1, "completed": 1, "failed": 1, "skipped": 0, "progress_percent": 50}
	for k, v := range want {
		if got[k].(float64) != v {
			t.Fatalf("stats %s = %v, want %v (%v)", k, got[k], v, got)
		}
	}

	cards := e.must(200, "GET", "/api/v1/campaigns/"+id+"/cards?page_size=10", nil)
	if cards.Body["total"].(float64) != 4 || cards.Body["page_size"].(float64) != 10 {
		t.Fatalf("cards: %s", cards.Raw)
	}
	byID := map[string]map[string]any{}
	for _, c := range cards.list() {
		byID[c.(map[string]any)["card_id"].(string)] = c.(map[string]any)
	}
	done := byID[f.cardIDs[0]]
	p := done["por"].(map[string]any)
	if done["status"] != "completed" || done["step"].(float64) != 1 || done["total_steps"].(float64) != 1 ||
		done["attempts"].(float64) != 2 || done["last_mt_id"] != mt.String() || done["response_data_hex"] != "00f120ffffff" ||
		p["counter"] != "000000000a" || p["tar"] != "b00011" || p["commands_executed"].(float64) != 2 || p["transport"] != "deliver_report" ||
		done["iccid"] == "" || done["imsi"] == "" || done["msisdn"] == "" {
		t.Fatalf("completed card: %v", done)
	}
	if c := byID[f.cardIDs[1]]; c["status"] != "failed" || c["attempts"].(float64) != 3 || c["last_error"] != "DLR UNDELIV" || c["por"] != nil || c["response_data_hex"] != "" {
		t.Fatalf("failed card: %v", c)
	}
	if c := byID[f.cardIDs[2]]; c["status"] != "queued" || c["attempts"].(float64) != 0 {
		t.Fatalf("queued card: %v", c)
	}
	if c := byID[f.cardIDs[3]]; c["status"] != "awaiting_dlr" {
		t.Fatalf("waiting card: %v", c)
	}
	for status, n := range map[string]float64{"awaiting_dlr": 1, "awaiting_por": 0, "completed": 1, "pending": 0} {
		if r := e.must(200, "GET", "/api/v1/campaigns/"+id+"/cards?status="+status, nil); r.Body["total"].(float64) != n {
			t.Fatalf("filter %s: %s", status, r.Raw)
		}
	}
	if r := e.admin("GET", "/api/v1/campaigns/"+id+"/cards?status=awaiting_mo", nil); r.Status != http.StatusBadRequest {
		t.Fatalf("unknown status as filter: %d", r.Status)
	}

	// Messages.
	msgs := e.must(200, "GET", fmt.Sprintf("/api/v1/monitoring/messages?campaign_id=%s&card_id=%s", id, f.cardIDs[0]), nil)
	if msgs.Body["total"].(float64) != 2 || msgs.list()[0].(map[string]any)["direction"] != "MO" {
		t.Fatalf("messages (newest first): %s", msgs.Raw)
	}
	mtView := e.must(200, "GET", "/api/v1/monitoring/messages?direction=mt&msisdn=88200000001", nil).list()[0].(map[string]any)
	if mtView["id"] != mt.String() || mtView["script_hex"] != "aabb" || mtView["secured_hex"] != "0270" || mtView["counter"] != "000000000a" ||
		mtView["mo_id"] != mo.String() || mtView["deliver_report_hex"] != "0001" || mtView["error"] != "" ||
		mtView["por"].(map[string]any)["counter"] != "000000000a" || mtView["msisdn"] != "88200000001" || mtView["payload_hex"] != "" {
		t.Fatalf("MT message: %v", mtView)
	}
	moView := e.must(200, "GET", "/api/v1/monitoring/messages/"+mo.String(), nil).data()
	if moView["direction"] != "MO" || moView["payload_hex"] != "027100" || moView["script_hex"] != "" || moView["mt_id"] != mt.String() ||
		moView["counter"] != nil || moView["msisdn"] == "" {
		t.Fatalf("MO message: %v", moView)
	}
	if r := e.admin("GET", "/api/v1/monitoring/messages?status=failed", nil); r.Body["total"].(float64) != 0 {
		t.Fatalf("status filter: %s", r.Raw)
	}
	if r := e.admin("GET", "/api/v1/monitoring/messages/"+uuid.NewString(), nil); r.Status != http.StatusNotFound {
		t.Fatalf("unknown message: %d", r.Status)
	}
	if r := e.admin("GET", "/api/v1/monitoring/messages?direction=up", nil); r.Status != http.StatusBadRequest {
		t.Fatalf("bad direction: %d", r.Status)
	}
	if r := e.must(200, "GET", "/api/v1/cards/"+f.cardIDs[0]+"/messages?page_size=1", nil); r.Body["total"].(float64) != 2 || len(r.list()) != 1 || r.Body["total_pages"].(float64) != 2 {
		t.Fatalf("card messages: %s", r.Raw)
	}

	// Error summary, health, dashboard.
	errs := e.must(200, "GET", "/api/v1/monitoring/errors", nil).data()
	ce := errs["campaign_errors"].([]any)
	if len(ce) != 1 || ce[0].(map[string]any)["failed_count"].(float64) != 1 || errs["status_errors"] == nil || errs["dlr_errors"] == nil || errs["por_errors"] == nil {
		t.Fatalf("errors: %v", errs)
	}
	health := e.must(200, "GET", "/api/v1/monitoring/health", nil).data()
	if health["status"] != "healthy" || health["timestamp"] == nil || len(health["components"].([]any)) == 0 {
		t.Fatalf("health: %v", health)
	}
	kpis := e.must(200, "GET", "/api/v1/dashboard/kpis", nil).data()
	if kpis["total_cards"].(float64) != 4 || kpis["mt_messages"].(float64) != 1 || kpis["active_campaigns"].(float64) != 1 {
		t.Fatalf("kpis: %v", kpis)
	}
	if act := e.must(200, "GET", "/api/v1/dashboard/activity", nil).list(); len(act) != 2 || act[0].(map[string]any)["iccid"] == "" {
		t.Fatalf("activity: %v", act)
	}
	e.must(200, "GET", "/api/v1/dashboard/sms-throughput", nil)

	// Retry the failed card of the running campaign: back to pending at the
	// first command, and the engine is told.
	rev := e.count("SELECT work_rev FROM campaigns WHERE id = ?", id)
	// A card whose command may have run is not sent again with the failed ones.
	e.exec(`INSERT INTO card_states (card_group, card_id, campaign_id, status, current_step, retry_count, transition_seq, updated_at)
		VALUES (card_group(?), ?, ?, 'unknown', 1, 0, 3, now())`, f.cardIDs[0], f.cardIDs[0], id)
	testdb.Totals(t, e.db, id)
	retried := e.must(200, "POST", "/api/v1/campaigns/"+id+"/retry-failed", nil).data()
	rs := retried["stats"].(map[string]any)
	if retried["status"] != "running" || rs["failed"].(float64) != 0 || rs["pending"].(float64) != 1 || rs["unknown"].(float64) != 1 {
		t.Fatalf("retry: %v", retried)
	}
	if n := e.count("SELECT work_rev FROM campaigns WHERE id = ?", id); n != rev+1 {
		t.Fatalf("work_rev: %d -> %d", rev, n)
	}
	if n := e.count(`SELECT count(*) FROM campaign_cards(?, now() - INTERVAL '2 hours') WHERE card_id = ?
		AND status = 'pending' AND retry_count = 0 AND last_error = '' AND transition_seq = 2`, id, f.cardIDs[1]); n != 1 {
		t.Fatal("retried card state")
	}
	if r := e.admin("POST", "/api/v1/campaigns/"+id+"/retry-failed", nil); r.Status != http.StatusConflict {
		t.Fatalf("retry without failed cards: %d", r.Status)
	}
	e.exec("UPDATE campaigns SET status = 'completed' WHERE id = ?", id)
	if r := e.admin("POST", "/api/v1/campaigns/"+id+"/retry-failed", nil); r.Status != http.StatusConflict {
		t.Fatalf("retry completed: %d", r.Status)
	}
}
