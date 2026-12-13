package controlplane_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ota-platform/internal/integration"
)

// session is a browser signed in with the session cookie.
type session struct {
	e      *env
	cookie string
}

func (e *env) signIn(user, password string) (*session, resp) {
	e.t.Helper()
	r, res := e.rawJSON("POST", "/api/v1/auth/sign-in", "", map[string]any{"username": user, "password": password}, nil)
	for _, c := range res.Result().Cookies() {
		if c.Name == "ota_session" && c.Value != "" {
			if !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Path != "/" {
				e.t.Fatalf("session cookie attributes: %+v", c)
			}
			return &session{e: e, cookie: c.Value}, r
		}
	}
	return nil, r
}

func (s *session) call(method, path string, body any) resp {
	s.e.t.Helper()
	r, _ := s.e.rawJSON(method, path, "", body, map[string]string{
		"Cookie": "ota_session=" + s.cookie, "X-Requested-With": "ota-console"})
	return r
}

func (e *env) rawJSON(method, path, key string, body any, headers map[string]string) (resp, *httptest.ResponseRecorder) {
	e.t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rd)
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	e.router.ServeHTTP(w, req)
	r := resp{Status: w.Code, Raw: w.Body.Bytes()}
	_ = json.Unmarshal(r.Raw, &r.Body)
	return r, w
}

func (e *env) key(name, role string) string {
	e.t.Helper()
	return e.must(201, "POST", "/api/v1/keys", map[string]any{"name": name, "role": role}).data()["key"].(string)
}

// Card keys are written only by key custodians and admins.
func TestKeyWritesNeedKeyRole(t *testing.T) {
	e := newEnv(t)
	f := e.fixture("kw", 1)
	op := e.key("ops", "operator")
	kc := e.key("custodian", "key_custodian")
	view := e.key("viewer", "viewer")

	withKeys := e.cardBody(f.profileID, 10, "kw")
	noKeys := e.cardBody(f.profileID, 11, "kw")
	delete(noKeys, "kic")
	delete(noKeys, "kid")

	if r := e.request("POST", "/api/v1/cards", op, withKeys); r.Status != http.StatusForbidden || !strings.Contains(r.errText(), "key custodian") {
		t.Fatalf("operator wrote card keys: %d %s", r.Status, r.Raw)
	}
	if r := e.request("POST", "/api/v1/cards", view, noKeys); r.Status != http.StatusForbidden {
		t.Fatalf("viewer created a card: %d", r.Status)
	}
	if r := e.request("POST", "/api/v1/cards", kc, noKeys); r.Status != http.StatusForbidden {
		t.Fatalf("key custodian created a card without keys (needs operate): %d", r.Status)
	}
	if r := e.request("POST", "/api/v1/cards", op, noKeys); r.Status != http.StatusCreated {
		t.Fatalf("operator card without keys: %d %s", r.Status, r.Raw)
	}
	if r := e.request("POST", "/api/v1/cards", kc, withKeys); r.Status != http.StatusCreated {
		t.Fatalf("key custodian card with keys: %d %s", r.Status, r.Raw)
	}
	card := f.cardIDs[0]
	if r := e.request("PUT", "/api/v1/cards/"+card, op, map[string]any{"kic": strings.Repeat("33", 16)}); r.Status != http.StatusForbidden {
		t.Fatalf("operator changed a key: %d", r.Status)
	}
	if r := e.request("PUT", "/api/v1/cards/"+card, op, map[string]any{"status": "inactive"}); r.Status != http.StatusOK {
		t.Fatalf("operator changed the status: %d %s", r.Status, r.Raw)
	}
	csv := "iccid,imsi,msisdn,profile_name,kic,kid\n8988200000000077777,001010000000077,88200777777,kw," +
		strings.Repeat("11", 16) + "," + strings.Repeat("22", 16) + "\n"
	if r := e.upload("/api/v1/cards/import", op, "c.csv", csv); r.Status != http.StatusForbidden {
		t.Fatalf("operator imported cards with keys: %d", r.Status)
	}
	if r := e.upload("/api/v1/cards/import", kc, "c.csv", csv); r.Status != http.StatusOK && r.Status != http.StatusCreated {
		t.Fatalf("custodian import: %d %s", r.Status, r.Raw)
	}
	for _, path := range []string{"/api/v1/key-imports", "/api/v1/keystore"} {
		if r := e.request("GET", path, op, nil); r.Status != http.StatusForbidden {
			t.Fatalf("operator GET %s: %d", path, r.Status)
		}
		if r := e.request("GET", path, kc, nil); r.Status != http.StatusOK {
			t.Fatalf("custodian GET %s: %d %s", path, r.Status, r.Raw)
		}
	}
	st := e.request("GET", "/api/v1/keystore", kc, nil).data()
	if st["backend"] != "software" || st["master_key_id"] == "" || st["keys"].(float64) < 2 {
		t.Fatalf("key store status: %v", st)
	}
	if r := e.request("GET", "/api/v1/users", kc, nil); r.Status != http.StatusForbidden {
		t.Fatalf("custodian listed users: %d", r.Status)
	}

	// The trail names the refused key write, without any key value.
	var n int64
	e.db.Raw(`SELECT count(*) FROM audit_events WHERE action = 'card.create' AND outcome = 'denied' AND actor_name = 'ops'`).Scan(&n)
	if n != 1 {
		t.Fatalf("denied key write in the trail: %d", n)
	}
	var leak int64
	e.db.Raw(`SELECT count(*) FROM audit_events WHERE summary ILIKE ? OR details::text ILIKE ?`,
		"%"+strings.Repeat("11", 16)+"%", "%"+strings.Repeat("11", 16)+"%").Scan(&leak)
	if leak != 0 {
		t.Fatal("a key value reached the audit trail")
	}
}

func TestUsersAndSessions(t *testing.T) {
	e := newEnv(t)
	if st := e.request("GET", "/api/v1/auth/status", "", nil).data(); st["users"] != false {
		t.Fatalf("status before setup: %v", st)
	}
	if r := e.request("POST", "/api/v1/auth/setup", "", map[string]any{"api_key": "nope", "username": "ana", "password": "a long password 1"}); r.Status != http.StatusForbidden {
		t.Fatalf("setup with a wrong key: %d", r.Status)
	}
	viewerKey := e.key("viewer", "viewer")
	if r := e.request("POST", "/api/v1/auth/setup", "", map[string]any{"api_key": viewerKey, "username": "ana", "password": "a long password 1"}); r.Status != http.StatusForbidden {
		t.Fatalf("setup with a viewer key: %d", r.Status)
	}
	r, _ := e.rawJSON("POST", "/api/v1/auth/setup", "", map[string]any{"api_key": bootstrapKey, "username": "Ana", "display_name": "Ana Admin", "password": "a long password 1"}, nil)
	if r.Status != http.StatusCreated || r.data()["role"] != "admin" || r.data()["name"] != "ana" {
		t.Fatalf("setup: %d %s", r.Status, r.Raw)
	}
	if r := e.request("POST", "/api/v1/auth/setup", "", map[string]any{"api_key": bootstrapKey, "username": "bob", "password": "a long password 1"}); r.Status != http.StatusConflict {
		t.Fatalf("second setup: %d", r.Status)
	}

	admin, r := e.signIn("ana", "a long password 1")
	if admin == nil || r.data()["kind"] != "user" {
		t.Fatalf("sign in: %d %s", r.Status, r.Raw)
	}
	if me := admin.call("GET", "/api/v1/me", nil).data(); me["name"] != "ana" || me["display_name"] != "Ana Admin" || me["must_change_password"] == true {
		t.Fatalf("me: %v", me)
	}
	// Without the CSRF header a cookie cannot change anything.
	if r, _ := e.rawJSON("POST", "/api/v1/users", "", map[string]any{}, map[string]string{"Cookie": "ota_session=" + admin.cookie}); r.Status != http.StatusForbidden {
		t.Fatalf("cookie POST without the header: %d", r.Status)
	}
	if r := admin.call("POST", "/api/v1/users", map[string]any{"username": "op1", "role": "operator", "password": "short"}); r.Status != http.StatusUnprocessableEntity {
		t.Fatalf("short password: %d", r.Status)
	}
	u := admin.call("POST", "/api/v1/users", map[string]any{"username": "op1", "role": "operator", "password": "first password 12"})
	if u.Status != http.StatusCreated || u.data()["must_change_password"] != true {
		t.Fatalf("create user: %d %s", u.Status, u.Raw)
	}
	uid := u.data()["id"].(string)
	if r := admin.call("POST", "/api/v1/users", map[string]any{"username": "OP1", "role": "operator", "password": "first password 12"}); r.Status != http.StatusConflict {
		t.Fatalf("duplicate user: %d", r.Status)
	}

	// The new user must change the password before doing anything else.
	op, _ := e.signIn("op1", "first password 12")
	if r := op.call("GET", "/api/v1/campaigns", nil); r.Status != http.StatusForbidden {
		t.Fatalf("before the password change: %d", r.Status)
	}
	if r := op.call("POST", "/api/v1/me/password", map[string]any{"current_password": "wrong", "new_password": "second password 12"}); r.Status != http.StatusUnprocessableEntity {
		t.Fatalf("wrong current password: %d", r.Status)
	}
	if r := op.call("POST", "/api/v1/me/password", map[string]any{"current_password": "first password 12", "new_password": "second password 12"}); r.Status != http.StatusOK {
		t.Fatalf("change password: %d %s", r.Status, r.Raw)
	}
	if r := op.call("GET", "/api/v1/campaigns", nil); r.Status != http.StatusOK {
		t.Fatalf("after the password change: %d", r.Status)
	}
	if r := op.call("GET", "/api/v1/users", nil); r.Status != http.StatusForbidden {
		t.Fatalf("operator listed users: %d", r.Status)
	}

	// A new role signs the user out everywhere.
	if r := admin.call("PUT", "/api/v1/users/"+uid, map[string]any{"role": "viewer"}); r.Status != http.StatusOK || r.data()["role"] != "viewer" {
		t.Fatalf("role change: %d %s", r.Status, r.Raw)
	}
	if r := op.call("GET", "/api/v1/me", nil); r.Status != http.StatusUnauthorized {
		t.Fatalf("session after the role change: %d", r.Status)
	}
	op, _ = e.signIn("op1", "second password 12")
	if r := op.call("POST", "/api/v1/campaigns", map[string]any{}); r.Status != http.StatusForbidden {
		t.Fatalf("viewer created a campaign: %d", r.Status)
	}
	if r := admin.call("PUT", "/api/v1/users/"+uid, map[string]any{"disabled": true}); r.Status != http.StatusOK || r.data()["disabled_at"] == nil {
		t.Fatalf("disable: %d %s", r.Status, r.Raw)
	}
	if s, r := e.signIn("op1", "second password 12"); s != nil || r.Status != http.StatusUnauthorized {
		t.Fatalf("disabled user signed in: %d", r.Status)
	}
	// The last admin stays.
	me := admin.call("GET", "/api/v1/me", nil).data()
	if r := admin.call("PUT", "/api/v1/users/"+me["id"].(string), map[string]any{"role": "operator"}); r.Status != http.StatusConflict {
		t.Fatalf("demoted the last admin: %d", r.Status)
	}
	if r := admin.call("PUT", "/api/v1/users/"+me["id"].(string), map[string]any{"disabled": true}); r.Status != http.StatusConflict {
		t.Fatalf("disabled yourself: %d", r.Status)
	}

	// Guessing is slowed down.
	for i := 0; i < 5; i++ {
		if _, r := e.signIn("ana", "wrong password"); r.Status != http.StatusUnauthorized {
			t.Fatalf("wrong password %d: %d", i, r.Status)
		}
	}
	if _, r := e.signIn("ana", "a long password 1"); r.Status != http.StatusTooManyRequests {
		t.Fatalf("after 5 failures: %d", r.Status)
	}

	if r := admin.call("POST", "/api/v1/auth/sign-out", nil); r.Status != http.StatusNoContent {
		t.Fatalf("sign out: %d", r.Status)
	}
	if r := admin.call("GET", "/api/v1/me", nil); r.Status != http.StatusUnauthorized {
		t.Fatalf("after sign-out: %d", r.Status)
	}

	// The trail: sign-ins, user changes; append-only.
	var actions []string
	e.db.Raw(`SELECT action || ':' || outcome FROM audit_events WHERE at > now() - interval '1 minute' ORDER BY id`).Scan(&actions)
	joined := strings.Join(actions, " ")
	for _, want := range []string{"auth.setup:ok", "auth.sign_in:ok", "user.create:ok", "user.password_change:ok", "user.update:ok", "auth.sign_in:denied", "auth.sign_out:ok"} {
		if !strings.Contains(joined, want) {
			t.Errorf("trail lacks %s: %s", want, joined)
		}
	}
	if strings.Contains(joined, "password 12") {
		t.Fatal("a password reached the trail")
	}
	if err := e.db.Exec(`UPDATE audit_events SET summary = 'x'`).Error; err == nil {
		t.Fatal("audit_events can be changed")
	}
	if err := e.db.Exec(`DELETE FROM audit_events`).Error; err == nil {
		t.Fatal("audit_events can be deleted")
	}
	list := e.must(200, "GET", "/api/v1/audit?action=user.&page_size=100", nil)
	if list.Body["total"].(float64) < 3 {
		t.Fatalf("audit list: %s", list.Raw)
	}
	exp := e.serve(withKey(httptest.NewRequest("GET", "/api/v1/audit/export?action=auth.", nil), bootstrapKey))
	if exp.Status != 200 || !strings.HasPrefix(string(exp.Raw), "id,at,actor_kind") || !strings.Contains(string(exp.Raw), "auth.sign_in") {
		t.Fatalf("audit export: %d %s", exp.Status, exp.Raw)
	}
}

func withKey(req *http.Request, key string) *http.Request {
	req.Header.Set("Authorization", "Bearer "+key)
	return req
}

// Behind the IDNTEQ console the signed identity header names the user.
func TestConsoleIdentity(t *testing.T) {
	secret := []byte(strings.Repeat("s", 40))
	t.Setenv("OTA_IDENTITY_SECRET", string(secret))
	t.Setenv("OTA_INSTANCE", "otaplat")
	e := newEnv(t)
	call := func(method, path, token string, csrf bool) resp {
		h := map[string]string{"X-Idnteq-Identity": token}
		if csrf {
			h["X-Requested-With"] = "idnteq-console"
		}
		r, _ := e.rawJSON(method, path, "", map[string]any{}, h)
		return r
	}
	now := time.Now()
	viewer := integration.Sign(secret, "otaplat", "vera", "viewer", "", now, time.Minute)
	operator := integration.Sign(secret, "otaplat", "otto", "operator", "", now, time.Minute)
	if me := call("GET", "/api/v1/me", viewer, false).data(); me["kind"] != "console" || me["name"] != "vera" || me["role"] != "viewer" {
		t.Fatalf("console me: %v", me)
	}
	if r := call("POST", "/api/v1/campaigns", viewer, true); r.Status != http.StatusForbidden {
		t.Fatalf("console viewer POST: %d", r.Status)
	}
	if r := call("POST", "/api/v1/campaigns", operator, false); r.Status != http.StatusForbidden {
		t.Fatalf("console POST without the CSRF header: %d", r.Status)
	}
	if r := call("POST", "/api/v1/campaigns", operator, true); r.Status != http.StatusUnprocessableEntity && r.Status != http.StatusBadRequest {
		t.Fatalf("console operator POST (empty body): %d %s", r.Status, r.Raw)
	}
	for name, tok := range map[string]string{
		"other instance": integration.Sign(secret, "ota1", "otto", "operator", "", now, time.Minute),
		"expired":        integration.Sign(secret, "otaplat", "otto", "operator", "", now.Add(-5*time.Minute), time.Minute),
		"other secret":   integration.Sign([]byte(strings.Repeat("x", 40)), "otaplat", "otto", "operator", "", now, time.Minute),
		"bad role":       integration.Sign(secret, "otaplat", "otto", "root", "", now, time.Minute),
		"tampered":       operator[:len(operator)-2] + "AA",
	} {
		if r := call("GET", "/api/v1/me", tok, false); r.Status != http.StatusUnauthorized {
			t.Errorf("%s: %d", name, r.Status)
		}
	}
	// a product role from the console replaces the console role
	custodian := integration.Sign(secret, "otaplat", "kai", "viewer", "key_custodian", now, time.Minute)
	if me := call("GET", "/api/v1/me", custodian, false).data(); me["role"] != "key_custodian" {
		t.Fatalf("console key custodian: %v", me)
	}
	if r := call("GET", "/api/v1/key-imports", custodian, false); r.Status != http.StatusOK {
		t.Fatalf("console key custodian key imports: %d", r.Status)
	}
	if r := call("GET", "/api/v1/key-imports", operator, false); r.Status != http.StatusForbidden {
		t.Fatalf("console operator key imports: %d", r.Status)
	}
	if r := call("GET", "/api/v1/me", integration.Sign(secret, "otaplat", "kai", "viewer", "auditor", now, time.Minute), false); r.Status != http.StatusUnauthorized {
		t.Errorf("unknown product role: %d", r.Status)
	}
	var n int64
	e.db.Raw(`SELECT count(*) FROM audit_events WHERE actor_kind = 'console' AND actor_name = 'vera' AND outcome = 'denied'`).Scan(&n)
	if n != 1 {
		t.Fatalf("console user in the trail: %d", n)
	}
}
