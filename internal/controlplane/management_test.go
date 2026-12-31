package controlplane_test

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"ota-platform/internal/keyrotation"
	"ota-platform/internal/keystore"
	"ota-platform/internal/msgid"
	"ota-platform/internal/pipeline"
	"ota-platform/pkg/globalplatform"
)

// user creates a signed-in user who has set their own password.
func (e *env) user(admin *session, name, role string) *session {
	e.t.Helper()
	if r := admin.call("POST", "/api/v1/users", map[string]any{"username": name, "role": role, "password": "first password 12"}); r.Status != http.StatusCreated {
		e.t.Fatalf("create %s: %d %s", name, r.Status, r.Raw)
	}
	s, _ := e.signIn(name, "first password 12")
	if r := s.call("POST", "/api/v1/me/password", map[string]any{"current_password": "first password 12", "new_password": "second password 12"}); r.Status != http.StatusOK {
		e.t.Fatalf("password of %s: %d %s", name, r.Status, r.Raw)
	}
	return s
}

// setupAdmin makes the first admin user and signs in.
func (e *env) setupAdmin() *session {
	e.t.Helper()
	if r := e.request("POST", "/api/v1/auth/setup", "", map[string]any{"api_key": bootstrapKey, "username": "ana", "password": "a long password 1"}); r.Status != http.StatusCreated {
		e.t.Fatalf("setup: %d %s", r.Status, r.Raw)
	}
	s, _ := e.signIn("ana", "a long password 1")
	return s
}

func TestSettings(t *testing.T) {
	e := newEnv(t)
	t.Setenv("OTA_TEST_PLAIN", "shown-value")
	t.Setenv("OTA_TEST_SECRET_TOKEN", "hidden-value")
	t.Setenv("ENGINE_TEST_PASSWORD", "hidden-value")
	viewer, op := e.key("viewer", "viewer"), e.key("ops", "operator")
	before := e.count("SELECT COALESCE(max(id), 0) FROM audit_events")

	r := e.request("GET", "/api/v1/settings", viewer, nil)
	if r.Status != 200 || r.data()["start_approval"] != "off" || r.data()["default_send_window"] != nil || r.data()["message_retention_days"] != float64(0) {
		t.Fatalf("settings: %d %s", r.Status, r.Raw)
	}
	if !bytes.Contains(r.Raw, []byte("shown-value")) || bytes.Contains(r.Raw, []byte("hidden-value")) {
		t.Fatalf("environment: %s", r.Raw)
	}

	for _, k := range []string{viewer, op} {
		if r := e.request("PUT", "/api/v1/settings", k, map[string]any{"start_approval": "all"}); r.Status != http.StatusForbidden {
			t.Fatalf("non-admin changed the settings: %d", r.Status)
		}
	}
	for _, bad := range []map[string]any{
		{"product_name": "x"},
		{"start_approval": "sometimes"},
		{"message_retention_days": 4000},
		{"default_send_window": map[string]any{"start": "25:00", "end": "08:00", "time_zone": "UTC"}},
		{"default_send_window": map[string]any{"start": "08:00", "end": "20:00", "time_zone": "Mars/Base"}},
	} {
		if r := e.admin("PUT", "/api/v1/settings", bad); r.Status != http.StatusUnprocessableEntity {
			t.Fatalf("%v: %d %s", bad, r.Status, r.Raw)
		}
	}
	win := map[string]any{"start": "08:00", "end": "20:00", "time_zone": "Europe/Lisbon", "days": []int{1, 2, 3, 4, 5}}
	v := e.must(200, "PUT", "/api/v1/settings", map[string]any{"start_approval": "key_changes", "default_send_window": win, "message_retention_days": 30}).data()
	dw, _ := v["default_send_window"].(map[string]any)
	if v["start_approval"] != "key_changes" || v["message_retention_days"] != float64(30) || v["updated_by"] != "key:bootstrap" ||
		dw["time_zone"] != "Europe/Lisbon" || dw["start"] != "08:00" {
		t.Fatalf("changed: %v", v)
	}
	if got := e.must(200, "GET", "/config.json", nil).Body["message_retention_days"]; got != float64(30) {
		t.Fatalf("runtime config retention: %v", got)
	}
	v = e.must(200, "PUT", "/api/v1/settings", map[string]any{"default_send_window": nil, "message_retention_days": 0}).data()
	if v["default_send_window"] != nil || v["message_retention_days"] != float64(0) || v["start_approval"] != "key_changes" {
		t.Fatalf("cleared: %v", v)
	}
	var summaries []string
	e.db.Raw(`SELECT summary FROM audit_events WHERE action = 'settings.update' AND outcome = 'ok' AND id > ? ORDER BY id`, before).Scan(&summaries)
	if len(summaries) != 2 || !strings.Contains(summaries[0], "start approval off → key_changes") || !strings.Contains(summaries[1], "message retention 30 days → keep") {
		t.Fatalf("audit: %q", summaries)
	}
	if n := e.count("SELECT count(*) FROM audit_events WHERE action = 'settings.update' AND outcome = 'denied' AND id > ?", before); n != 2 {
		t.Fatalf("denied audit events: %d", n)
	}
}

func TestSMSCRateCap(t *testing.T) {
	e := newEnv(t)
	throttle := pipeline.NewThrottle()
	e.api.SetThrottle(throttle)
	e.api.SetSMSCLink(fakeLink{}, pipeline.NewLinkGate(), func() int64 { return 0 })
	op := e.key("ops", "operator")

	if r := e.request("PUT", "/api/v1/smsc/rate-cap", op, map[string]any{"rate_cap_sms_per_sec": 50}); r.Status != http.StatusForbidden {
		t.Fatalf("operator set the cap: %d", r.Status)
	}
	for _, bad := range []any{0, 100001, "fast"} {
		if r := e.admin("PUT", "/api/v1/smsc/rate-cap", map[string]any{"rate_cap_sms_per_sec": bad}); r.Status != 422 && r.Status != 400 {
			t.Fatalf("cap %v: %d", bad, r.Status)
		}
	}
	v := e.must(200, "PUT", "/api/v1/smsc/rate-cap", map[string]any{"rate_cap_sms_per_sec": 50}).data()
	if v["rate_cap_sms_per_sec"] != float64(50) || throttle.Cap() != 50 {
		t.Fatalf("cap: %v (throttle %d)", v["rate_cap_sms_per_sec"], throttle.Cap())
	}
	if got := e.must(200, "GET", "/api/v1/settings", nil).data()["smsc_rate_cap_sms_per_sec"]; got != float64(50) {
		t.Fatalf("settings cap: %v", got)
	}
	e.must(200, "PUT", "/api/v1/smsc/rate-cap", map[string]any{"rate_cap_sms_per_sec": nil})
	if throttle.Cap() != 0 {
		t.Fatalf("cap not removed: %d", throttle.Cap())
	}
	if n := e.count("SELECT count(*) FROM audit_events WHERE action = 'smsc_link.rate_cap' AND outcome = 'ok'"); n < 2 {
		t.Fatalf("audit events: %d", n)
	}
}

// closedWindow is a one-minute window six hours away, so closed now.
func closedWindow() map[string]any {
	at := time.Now().UTC().Add(6 * time.Hour)
	return map[string]any{"start": at.Format("15:04"), "end": at.Add(time.Minute).Format("15:04"), "time_zone": "UTC"}
}

func TestCampaignSendWindow(t *testing.T) {
	e := newEnv(t)
	windows := pipeline.NewSendWindows()
	e.api.SetSendWindows(windows)
	f := e.fixture("win", 1)
	body := func(win any) map[string]any {
		return map[string]any{"name": "win", "commands": []any{map[string]any{"application_id": f.appID, "script_hex": "00b0000001"}},
			"card_ids": f.cardIDs, "send_window": win}
	}
	if r := e.admin("POST", "/api/v1/campaigns", body(map[string]any{"start": "08:00", "end": "20:00", "time_zone": "Mars/Base"})); r.Status != 422 {
		t.Fatalf("bad time zone: %d %s", r.Status, r.Raw)
	}
	v := e.must(201, "POST", "/api/v1/campaigns", body(map[string]any{"start": "08:00", "end": "20:00", "time_zone": "Europe/Lisbon", "days": []int{1, 2, 3, 4, 5}})).data()
	w, _ := v["send_window"].(map[string]any)
	if w["time_zone"] != "Europe/Lisbon" || v["send_window_open"] == nil || v["send_window_changes_at"] == nil {
		t.Fatalf("window: %v", v)
	}
	id := v["id"].(string)
	path := "/api/v1/campaigns/" + id + "/send-window"

	viewer := e.key("viewer", "viewer")
	if r := e.request("PUT", path, viewer, map[string]any{"send_window": nil}); r.Status != http.StatusForbidden {
		t.Fatalf("viewer: %d", r.Status)
	}
	v = e.must(200, "PUT", path, map[string]any{"send_window": closedWindow()}).data()
	if v["send_window_open"] != false {
		t.Fatalf("closed window: %v", v)
	}
	if closed, _ := windows.Closed(id); !closed {
		t.Fatal("the engine does not hold the campaign")
	}
	v = e.must(200, "PUT", path, map[string]any{"send_window": nil}).data()
	if v["send_window"] != nil || v["send_window_open"] != nil {
		t.Fatalf("removed: %v", v)
	}
	if closed, _ := windows.Closed(id); closed {
		t.Fatal("the engine still holds the campaign")
	}
	if n := e.count("SELECT count(*) FROM audit_events WHERE action = 'campaign.send_window' AND object_id = ? AND outcome = 'ok'", id); n != 2 {
		t.Fatalf("audit events: %d", n)
	}
	e.must(200, "POST", "/api/v1/campaigns/"+id+"/abort", nil)
	if r := e.admin("PUT", path, map[string]any{"send_window": closedWindow()}); r.Status != http.StatusConflict {
		t.Fatalf("window of an aborted campaign: %d", r.Status)
	}
}

func TestCampaignApproval(t *testing.T) {
	e := newEnv(t)
	admin := e.setupAdmin()
	op1, op2 := e.user(admin, "op1", "operator"), e.user(admin, "op2", "operator")
	f := e.fixture("appr", 1)
	create := func(s *session) string {
		r := s.call("POST", "/api/v1/campaigns", map[string]any{"name": "appr",
			"commands": []any{map[string]any{"application_id": f.appID, "script_hex": "00b0000001"}}, "card_ids": f.cardIDs})
		if r.Status != http.StatusCreated {
			t.Fatalf("create: %d %s", r.Status, r.Raw)
		}
		return r.data()["id"].(string)
	}

	// Off: nothing to approve.
	id := create(op1)
	if r := op2.call("POST", "/api/v1/campaigns/"+id+"/approve", nil); r.Status != http.StatusConflict {
		t.Fatalf("approval while off: %d %s", r.Status, r.Raw)
	}
	if r := admin.call("PUT", "/api/v1/settings", map[string]any{"start_approval": "all"}); r.Status != 200 {
		t.Fatalf("settings: %d %s", r.Status, r.Raw)
	}
	v := op1.call("GET", "/api/v1/campaigns/"+id, nil).data()
	if v["approval_required"] != true || v["approved_by"] != nil {
		t.Fatalf("view: %v", v)
	}
	if r := op1.call("POST", "/api/v1/campaigns/"+id+"/start", nil); r.Status != http.StatusConflict || !strings.Contains(r.errText(), "second person") {
		t.Fatalf("start without approval: %d %s", r.Status, r.Raw)
	}
	if r := op1.call("POST", "/api/v1/campaigns/"+id+"/approve", nil); r.Status != http.StatusForbidden {
		t.Fatalf("creator approved: %d %s", r.Status, r.Raw)
	}
	if r := e.admin("POST", "/api/v1/campaigns/"+id+"/approve", nil); r.Status != http.StatusForbidden {
		t.Fatalf("API key approved: %d %s", r.Status, r.Raw)
	}
	viewer := e.user(admin, "vi", "viewer")
	if r := viewer.call("POST", "/api/v1/campaigns/"+id+"/approve", nil); r.Status != http.StatusForbidden {
		t.Fatalf("viewer approved: %d", r.Status)
	}
	v = op2.call("POST", "/api/v1/campaigns/"+id+"/approve", nil).data()
	if v["approved_by"] != "op2" || v["approved_at"] == nil {
		t.Fatalf("approved: %v", v)
	}
	if r := admin.call("POST", "/api/v1/campaigns/"+id+"/approve", nil); r.Status != http.StatusConflict {
		t.Fatalf("second approval: %d", r.Status)
	}
	if r := op1.call("POST", "/api/v1/campaigns/"+id+"/start", nil); r.Status != http.StatusOK {
		t.Fatalf("start after approval: %d %s", r.Status, r.Raw)
	}
	var summary string
	e.db.Raw(`SELECT summary FROM audit_events WHERE action = 'campaign.approve' AND object_id = ? AND outcome = 'ok'`, id).Scan(&summary)
	if summary != "Approved by op2 (created by op1)" {
		t.Fatalf("audit: %q", summary)
	}

	// key_changes: an ordinary campaign starts without approval.
	admin.call("PUT", "/api/v1/settings", map[string]any{"start_approval": "key_changes"})
	id = create(op1)
	if v := op1.call("GET", "/api/v1/campaigns/"+id, nil).data(); v["approval_required"] != false {
		t.Fatalf("ordinary campaign under key_changes: %v", v)
	}
	if r := op1.call("POST", "/api/v1/campaigns/"+id+"/start", nil); r.Status != http.StatusOK {
		t.Fatalf("ordinary start: %d %s", r.Status, r.Raw)
	}
}

type evicter struct {
	mu   sync.Mutex
	card []string
}

func (f *evicter) EvictCard(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.card = append(f.card, id)
}

func TestCounterResync(t *testing.T) {
	e := newEnv(t)
	ev := &evicter{}
	e.api.SetCounterEvicter(ev)
	f := e.fixture("cnt", 1)
	card := f.cardIDs[0]
	path := "/api/v1/cards/" + card + "/counters"

	r := e.must(200, "GET", path, nil)
	l := r.list()
	if len(l) != 1 || r.Body["busy"] != "" || r.Body["time_floor"] != false {
		t.Fatalf("counters: %s", r.Raw)
	}
	if a := l[0].(map[string]any); a["counter"] != float64(0) || a["counter_hex"] != "0000000000" || a["last_por"] != nil || a["out_of_step"] != false {
		t.Fatalf("application: %v", a)
	}

	// The card refused a counter as too low.
	por := `{"status_code": 2, "status_text": "counter low", "ok": false, "tar": "B00011", "counter": "0000000010", "transport": "deliver_report"}`
	mo := msgid.New()
	e.exec(`INSERT INTO message_events (message_id, sent_at, event_at, event, card_id, direction, status, por)
		VALUES (?, message_time(?), now(), 0, ?, 'MO', 'received', ?::jsonb)`, mo, mo, card, por)
	a := e.must(200, "GET", path, nil).list()[0].(map[string]any)
	lp, _ := a["last_por"].(map[string]any)
	if a["out_of_step"] != true || lp["counter"] != "0000000010" || lp["status_code"] != float64(2) {
		t.Fatalf("after the PoR: %v", a)
	}

	appPath := path + "/" + f.appID
	op := e.key("ops", "operator")
	viewer := e.key("viewer", "viewer")
	if r := e.request("PUT", appPath, viewer, map[string]any{"counter": 32}); r.Status != http.StatusForbidden {
		t.Fatalf("viewer: %d", r.Status)
	}
	for _, bad := range []any{-1, float64(1 << 40), "00000000zz", "0010"} {
		if r := e.request("PUT", appPath, op, map[string]any{"counter": bad}); r.Status != 422 && r.Status != 400 {
			t.Fatalf("counter %v: %d", bad, r.Status)
		}
	}
	if r := e.request("PUT", path+"/"+uuid.NewString(), op, map[string]any{"counter": 1}); r.Status != http.StatusNotFound {
		t.Fatalf("unknown application: %d", r.Status)
	}
	r = e.request("PUT", appPath, op, map[string]any{"counter": "0000000020"})
	if r.Status != 200 || r.list()[0].(map[string]any)["counter"] != float64(32) {
		t.Fatalf("resync: %d %s", r.Status, r.Raw)
	}
	if len(ev.card) != 1 || ev.card[0] != card {
		t.Fatalf("cache not evicted: %v", ev.card)
	}
	var summary string
	e.db.Raw(`SELECT summary FROM audit_events WHERE action = 'card.counter_resync' AND object_id = ? AND outcome = 'ok'`, card).Scan(&summary)
	if !strings.Contains(summary, "0000000000 → 0000000020") || !strings.Contains(summary, "b00011") {
		t.Fatalf("audit: %q", summary)
	}

	// Not while the card is in a running campaign.
	e.must(201, "POST", "/api/v1/campaigns", map[string]any{"name": "busy",
		"commands": []any{map[string]any{"application_id": f.appID, "script_hex": "00b0000001"}}, "card_ids": f.cardIDs, "start": true})
	if r := e.request("PUT", appPath, op, map[string]any{"counter": 64}); r.Status != http.StatusConflict {
		t.Fatalf("resync during a campaign: %d %s", r.Status, r.Raw)
	}
	if busy := e.must(200, "GET", path, nil).Body["busy"]; busy != "busy" {
		t.Fatalf("busy: %v", busy)
	}
}

// putKeySet writes an active AES key set (KIc, KID, KIK) for the card.
func (e *env) putKeySet(cardID string, kvn byte, seed byte) {
	e.t.Helper()
	keys := make([]keystore.KeyValue, 3)
	for i, typ := range []string{keystore.TypeKIc, keystore.TypeKID, keystore.TypeKIK} {
		keys[i] = keystore.KeyValue{KVN: kvn, KID: byte(i + 1), Type: typ, Algorithm: keystore.AlgAES, Value: bytes.Repeat([]byte{seed + byte(i)}, 16)}
	}
	if err := e.ks.PutKeys(context.Background(), e.db, uuid.MustParse(cardID), "test", keys); err != nil {
		e.t.Fatal(err)
	}
}

func TestKeyRotation(t *testing.T) {
	e := newEnv(t)
	f := e.fixture("rot", 2)
	op, kc := e.key("ops", "operator"), e.key("custodian", "key_custodian")
	// Each card uses its own key set (3 here). Moving a card to another set
	// is a key custodian's change and needs keys there.
	if r := e.request("PUT", "/api/v1/cards/"+f.cardIDs[0], op, map[string]any{"kvn": 5}); r.Status != http.StatusForbidden {
		t.Fatalf("operator moves the key set: %d", r.Status)
	}
	if r := e.request("PUT", "/api/v1/cards/"+f.cardIDs[0], kc, map[string]any{"kvn": 5}); r.Status != 422 || !strings.Contains(r.errText(), "key set 05") {
		t.Fatalf("move to an empty key set: %d %s", r.Status, r.Raw)
	}
	for i, c := range f.cardIDs {
		e.putKeySet(c, 3, byte(0x10*(i+1)))
		if v := e.must(200, "GET", "/api/v1/cards/"+c, nil).data(); v["kvn"].(float64) != 3 || v["key_state"] != nil {
			t.Fatalf("card: %v", v)
		}
	}
	body := map[string]any{"name": "rotate", "application_id": f.appID, "to_kvn": 4, "card_ids": f.cardIDs}

	if r := e.request("POST", "/api/v1/key-rotations", op, body); r.Status != http.StatusForbidden {
		t.Fatalf("operator: %d", r.Status)
	}
	if r := e.admin("POST", "/api/v1/campaigns", map[string]any{"name": "x", "application_id": f.appID,
		"template": map[string]any{"id": "key_rotation"}, "card_ids": f.cardIDs}); r.Status != 422 {
		t.Fatalf("key rotation through /campaigns: %d", r.Status)
	}
	for _, bad := range []map[string]any{
		{"to_kvn": 3},                            // the cards' own set
		{"to_kvn": 16},                           // SCP80 key sets are 1–15
		{"to_kvn": 4, "new_keys": "imported"},    // no pending keys
		{"to_kvn": 4, "new_keys": "handwritten"}, // unknown source
	} {
		b := map[string]any{"name": "bad", "application_id": f.appID, "card_ids": f.cardIDs}
		for k, v := range bad {
			b[k] = v
		}
		if r := e.request("POST", "/api/v1/key-rotations", kc, b); r.Status != 422 {
			t.Fatalf("%v: %d %s", bad, r.Status, r.Raw)
		}
	}
	if n := e.count("SELECT count(*) FROM card_keys WHERE kvn = 4"); n != 0 {
		t.Fatalf("a refused rotation left %d keys", n)
	}

	r := e.request("POST", "/api/v1/key-rotations", kc, body)
	if r.Status != http.StatusCreated {
		t.Fatalf("create: %d %s", r.Status, r.Raw)
	}
	v := r.data()
	id := v["id"].(string)
	if v["campaign_type"] != "key_rotation" || !strings.Contains(v["summary"].(string), "new key set 04") || v["created_by"] != "key:custodian" {
		t.Fatalf("campaign: %v", v)
	}
	if n := e.count("SELECT count(*) FROM card_keys WHERE kvn = 4 AND status = 'pending'"); n != 6 {
		t.Fatalf("pending keys: %d", n)
	}
	if n := e.count("SELECT count(*) FROM card_keys WHERE kvn = 3 AND status = 'active'"); n != 6 {
		t.Fatalf("active keys changed: %d", n)
	}
	if n := e.count("SELECT count(*) FROM audit_events WHERE action = 'key_rotation.create' AND object_id = ? AND outcome = 'ok'", id); n != 1 {
		t.Fatalf("audit: %d", n)
	}
	if l := e.must(200, "GET", "/api/v1/campaigns?type=key_rotation", nil).list(); len(l) != 1 {
		t.Fatalf("list by type: %d", len(l))
	}
	// Under key_changes the rotation needs a second person.
	e.must(200, "PUT", "/api/v1/settings", map[string]any{"start_approval": "key_changes"})
	if v := e.must(200, "GET", "/api/v1/campaigns/"+id, nil).data(); v["approval_required"] != true {
		t.Fatalf("approval: %v", v)
	}
	// A second rotation does not replace the first one's pending keys.
	if r := e.request("POST", "/api/v1/key-rotations", kc, body); r.Status != 422 || !strings.Contains(r.errText(), "pending keys") {
		t.Fatalf("second generated rotation: %d %s", r.Status, r.Raw)
	}

	// The PUT KEY of a card and the card's answer.
	ctx := context.Background()
	rot := keyrotation.New(e.ks, e.db, func(*gorm.DB, string) error { return nil })
	card := f.cardIDs[0]
	apdu, err := rot.PutKey(ctx, card, 3, 4)
	if err != nil {
		t.Fatal(err)
	}
	p, err := globalplatform.ParsePutKey(apdu)
	if err != nil || p.OldKVN != 3 || p.NewKVN != 4 || len(p.Keys) != 3 {
		t.Fatalf("PUT KEY %+v %v", p, err)
	}
	pending, err := e.ks.Values(ctx, e.db, uuid.MustParse(card), 4, []string{keystore.StatusPending}, nil)
	if err != nil || len(pending) != 3 {
		t.Fatalf("pending %d %v", len(pending), err)
	}
	kik := bytes.Repeat([]byte{0x12}, 16)
	block, _ := aes.NewCipher(kik)
	answer := []byte{4}
	for i, k := range p.Keys {
		plain := make([]byte, len(k.Ciphered))
		cipher.NewCBCDecrypter(block, make([]byte, 16)).CryptBlocks(plain, k.Ciphered)
		if k.Type != globalplatform.KeyTypeAES || !bytes.Equal(plain[:k.KeyLength], pending[i].Value) {
			t.Fatalf("key %d not ciphered with the KIK of key set 3", i+1)
		}
		answer = append(answer, k.KCV...)
	}
	if problem, err := rot.Confirm(ctx, card, 4, answer[:7]); err != nil || problem == "" {
		t.Fatalf("short answer confirmed: %q %v", problem, err)
	}
	if n := e.count("SELECT count(*) FROM card_keys WHERE card_id = ? AND kvn = 4 AND status = 'active'", card); n != 0 {
		t.Fatalf("keys activated on a wrong answer: %d", n)
	}
	if problem, err := rot.Confirm(ctx, card, 4, answer); err != nil || problem != "" {
		t.Fatalf("confirm: %q %v", problem, err)
	}
	var states []string
	e.db.Raw(`SELECT kvn || ':' || status FROM card_keys WHERE card_id = ? ORDER BY kvn, kid`, card).Scan(&states)
	if fmt.Sprint(states) != "[3:retired 3:retired 3:retired 4:active 4:active 4:active]" {
		t.Fatalf("key states: %v", states)
	}
	if n := e.count("SELECT count(*) FROM cards WHERE id = ? AND kvn = 4 AND key_state IS NULL", card); n != 1 {
		t.Fatal("the card does not use its new key set")
	}
	if n := e.count("SELECT count(*) FROM audit_events WHERE action = 'card.keys_activated' AND object_id = ? AND actor_kind = 'engine'", card); n != 1 {
		t.Fatalf("activation audit: %d", n)
	}
	// The next engine applies the same answer when this one died after that.
	if problem, err := rot.Confirm(ctx, card, 4, answer); err != nil || problem != "" {
		t.Fatalf("the same answer again: %q %v", problem, err)
	}
	if problem, err := rot.Confirm(ctx, card, 4, answer[:7]); err != nil || problem == "" {
		t.Fatalf("a short answer after the activation: %q %v", problem, err)
	}
	other := f.cardIDs[1]
	if n := e.count("SELECT count(*) FROM card_keys WHERE card_id = ? AND status = 'pending'", other); n != 3 {
		t.Fatalf("other card changed: %d", n)
	}

	// The other card's outcome is unknown: what the checks record.
	if kvn, ok, err := rot.PendingKVN(ctx, other, 0); err != nil || !ok || kvn != 4 {
		t.Fatalf("pending set %d %v %v", kvn, ok, err)
	}
	if _, ok, _ := rot.PendingKVN(ctx, other, 5); ok {
		t.Fatal("pending set 5")
	}
	kic, kid, err := rot.ProbeKeys(ctx, other, 4)
	if err != nil || len(kic) != 16 || len(kid) != 16 {
		t.Fatalf("probe keys %d %d %v", len(kic), len(kid), err)
	}
	cardState := func() string {
		var st []string
		e.db.Raw(`SELECT kvn || ':' || coalesce(key_state, '-') FROM cards WHERE id = ?`, other).Scan(&st)
		return fmt.Sprint(st)
	}
	if err := rot.KeepCurrent(ctx, other, true, "test"); err != nil || cardState() != "[3:rotation_not_applied]" {
		t.Fatalf("keep current: %s %v", cardState(), err)
	}
	if err := rot.NeedsAttention(ctx, other, "test"); err != nil || cardState() != "[3:needs_attention]" {
		t.Fatalf("needs attention: %s %v", cardState(), err)
	}
	if v := e.must(200, "GET", "/api/v1/cards/"+other, nil).data(); v["key_state"] != "needs_attention" || v["key_state_at"] == nil {
		t.Fatalf("card view: %v", v)
	}
	if n := e.count("SELECT count(*) FROM card_keys WHERE card_id = ? AND kvn = 3 AND status = 'active'", other); n != 3 {
		t.Fatalf("keys changed by a failed check: %d", n)
	}
	if err := rot.Activate(ctx, other, 4, "test"); err != nil || cardState() != "[4:-]" {
		t.Fatalf("activate: %s %v", cardState(), err)
	}
	states = nil
	e.db.Raw(`SELECT kvn || ':' || status FROM card_keys WHERE card_id = ? ORDER BY kvn, kid`, other).Scan(&states)
	if fmt.Sprint(states) != "[3:retired 3:retired 3:retired 4:active 4:active 4:active]" {
		t.Fatalf("key states after the check: %v", states)
	}
	if err := rot.KeepCurrent(ctx, other, false, "test"); err != nil || cardState() != "[4:-]" {
		t.Fatalf("keys checked: %s %v", cardState(), err)
	}
}

// Check card keys: a key_check campaign for one card, by a key custodian or
// an admin, never waiting for an approval.
func TestCheckCardKeys(t *testing.T) {
	e := newEnv(t)
	f := e.fixture("chk", 1)
	card := f.cardIDs[0]
	op, kc := e.key("ops", "operator"), e.key("custodian", "key_custodian")
	e.must(200, "PUT", "/api/v1/settings", map[string]any{"start_approval": "all"})
	if r := e.request("POST", "/api/v1/cards/"+card+"/check-keys", op, nil); r.Status != http.StatusForbidden {
		t.Fatalf("operator: %d", r.Status)
	}
	r := e.request("POST", "/api/v1/cards/"+card+"/check-keys", kc, nil)
	if r.Status != http.StatusCreated {
		t.Fatalf("check: %d %s", r.Status, r.Raw)
	}
	v := r.data()
	if v["campaign_type"] != "key_check" || v["approval_required"] != false || v["status"] == "draft" {
		t.Fatalf("campaign: %v", v)
	}
	if n := e.count("SELECT count(*) FROM audit_events WHERE action = 'card.check_keys' AND object_id = ? AND outcome = 'ok'", v["id"]); n != 1 {
		t.Fatalf("audit: %d", n)
	}
	if r := e.admin("POST", "/api/v1/campaigns", map[string]any{"name": "x", "application_id": f.appID,
		"template": map[string]any{"id": "key_check"}, "card_ids": f.cardIDs}); r.Status != 422 {
		t.Fatalf("key check through /campaigns: %d", r.Status)
	}
	// A profile without an application that answers cannot be checked.
	e.exec(`UPDATE applications SET por_mode = 'NO_REPLY' WHERE id = ?`, f.appID)
	if r := e.request("POST", "/api/v1/cards/"+card+"/check-keys", kc, nil); r.Status != 422 {
		t.Fatalf("no suitable application: %d %s", r.Status, r.Raw)
	}
}
