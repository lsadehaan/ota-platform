package controlplane_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"ota-platform/internal/controlplane"
	"ota-platform/internal/execstate"
	"ota-platform/internal/keystore"
	"ota-platform/internal/pgstore"
	"ota-platform/internal/testdb"
)

// The handler tests run against a real Postgres/TimescaleDB, set up by
// internal/testdb (TEST_DATABASE_URL); each test truncates the tables.

const bootstrapKey = "test-bootstrap-key"

func TestMain(m *testing.M) {
	gin.SetMode(gin.TestMode)
	os.Exit(testdb.Main(m))
}

func truncateAll(t *testing.T, db *gorm.DB) {
	t.Helper()
	err := db.Exec(`TRUNCATE profiles, applications, cards, card_counters, campaigns, campaign_commands,
		campaign_targets, cap_files, scripts, card_groups, card_group_members,
		card_states, message_events, api_keys, key_import_batches,
		users, user_sessions CASCADE`).Error
	if err != nil {
		t.Fatalf("truncate: %v", err)
	}
	if err := db.Exec(`UPDATE smsc_link SET sending = true, reason = '', changed_by = NULL, changed_at = NULL, rate_cap_sms_per_sec = NULL`).Error; err != nil {
		t.Fatalf("reset smsc_link: %v", err)
	}
	if err := db.Exec(`UPDATE engine_settings SET start_approval = 'off', default_send_window = NULL, message_retention_days = 0,
		card_state_retention_days = 0, card_state_retention_from = NULL, card_states_deleted_before = NULL, message_events_deleted_before = NULL,
		updated_by = NULL, updated_at = NULL`).Error; err != nil {
		t.Fatalf("reset engine_settings: %v", err)
	}
}

type env struct {
	t      *testing.T
	db     *gorm.DB
	svc    *controlplane.CampaignService
	api    *controlplane.API
	router *gin.Engine
	ks     *keystore.Store
}

// noEngine: the tests of the API run without the engine that owns the cards.
type noEngine struct{ controlplane.CoordinationStore }

func (noEngine) Poke() {}
func (noEngine) CacheCampaignCommands(context.Context, string, []execstate.CampaignCommandCache) error {
	return nil
}

// newEnv gives a test a clean database and the engine's router.
func newEnv(t *testing.T) *env {
	t.Helper()
	return newEnvOn(t, testdb.DB(t))
}

func newEnvOn(t *testing.T, db *gorm.DB) *env {
	t.Helper()
	truncateAll(t, db)
	t.Setenv("API_KEY", bootstrapKey)
	t.Setenv("OTA_WEB_DIR", "")
	log := zap.NewNop()
	if os.Getenv("OTA_TEST_LOG") != "" {
		log = zap.NewExample()
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	hub := controlplane.NewWSHub(log)
	go hub.Run(ctx)
	qs := pgstore.NewQueryStore(db)
	ks := keystore.NewStore(db, testWrapper(t), nil)
	svc := controlplane.NewCampaignService(db, noEngine{}, qs, hub, log)
	api, err := controlplane.NewAPI(db, svc, qs, ks, pgstore.NewCardCounterReader(db, log), hub, log)
	if err != nil {
		t.Fatal(err)
	}
	return &env{t: t, db: db, svc: svc, api: api, router: api.SetupRouter(), ks: ks}
}

// resp is a decoded JSON response.
type resp struct {
	Status int
	Body   map[string]any
	Raw    []byte
}

func (r resp) data() map[string]any {
	d, _ := r.Body["data"].(map[string]any)
	return d
}

func (r resp) list() []any {
	d, _ := r.Body["data"].([]any)
	return d
}

func (r resp) errText() string {
	s, _ := r.Body["error"].(string)
	return s
}

func (e *env) request(method, path, key string, body any) resp {
	e.t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			e.t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	return e.serve(req)
}

func (e *env) serve(req *http.Request) resp {
	e.t.Helper()
	w := httptest.NewRecorder()
	e.router.ServeHTTP(w, req)
	r := resp{Status: w.Code, Raw: w.Body.Bytes()}
	_ = json.Unmarshal(r.Raw, &r.Body)
	return r
}

// admin calls the API with the bootstrap key.
func (e *env) admin(method, path string, body any) resp {
	e.t.Helper()
	return e.request(method, path, bootstrapKey, body)
}

// must calls the API as admin and fails the test unless it answers status.
func (e *env) must(status int, method, path string, body any) resp {
	e.t.Helper()
	r := e.admin(method, path, body)
	if r.Status != status {
		e.t.Fatalf("%s %s: status %d, want %d: %s", method, path, r.Status, status, r.Raw)
	}
	return r
}

func (e *env) upload(path, key, filename, content string) resp {
	e.t.Helper()
	return e.uploadForm(path, key, filename, content, nil)
}

// uploadForm posts a multipart file with extra form fields.
func (e *env) uploadForm(path, key, filename, content string, fields map[string]string) resp {
	e.t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		_ = mw.WriteField(k, v)
	}
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		e.t.Fatal(err)
	}
	_, _ = io.WriteString(fw, content)
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, path, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+key)
	return e.serve(req)
}

// labApplication is the lab card's RFM application on tar.
func labApplication(tar string) map[string]any {
	return map[string]any{
		"name": "USIM RFM " + tar, "tar": tar,
		"kic_algo": "AES", "kic_mode": "AES_CBC",
		"kid_algo": "AES", "kid_mode": "AES_CMAC",
		"certification_mode": "CC", "ciphered": true, "counter_mode": "COUNTER_MUST_BE_HIGHER",
		"por_mode": "REPLY_ALWAYS", "por_protocol": "SMS_DELIVER_REPORT", "por_ciphered": true, "por_cert_mode": "CC",
	}
}

// fixture is a profile with one AES application and n cards.
type fixture struct {
	profileID string
	appID     string
	cardIDs   []string
}

func (e *env) fixture(name string, cards int) fixture {
	e.t.Helper()
	p := e.must(http.StatusCreated, "POST", "/api/v1/profiles", map[string]any{
		"name": name, "pid": 127, "dcs": 246, "buffer_size": 140, "max_concat_sms": 1,
		"applications": []any{labApplication("b00011")},
	}).data()
	f := fixture{profileID: p["id"].(string), appID: p["applications"].([]any)[0].(map[string]any)["id"].(string)}
	for i := 0; i < cards; i++ {
		c := e.must(http.StatusCreated, "POST", "/api/v1/cards", e.cardBody(f.profileID, i, name)).data()
		f.cardIDs = append(f.cardIDs, c["id"].(string))
	}
	return f
}

// cardBody builds a valid card on key set 3 (as the lab's cards); seed makes
// ICCID and MSISDN unique.
func (e *env) cardBody(profileID string, seed int, tag string) map[string]any {
	n := len(tag)*1000 + seed
	return map[string]any{
		"iccid":      fmt.Sprintf("89882%014d", n),
		"imsi":       "001010000000001",
		"msisdn":     fmt.Sprintf("88200%06d", n),
		"profile_id": profileID,
		"kvn":        3,
		"kic":        strings.Repeat("11", 16),
		"kid":        strings.Repeat("22", 16),
	}
}

func (e *env) count(sql string, args ...any) int64 {
	e.t.Helper()
	var n int64
	if err := e.db.Raw(sql, args...).Scan(&n).Error; err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *env) exec(sql string, args ...any) {
	e.t.Helper()
	if err := e.db.Exec(sql, args...).Error; err != nil {
		e.t.Fatal(err)
	}
}

// testWrapper is a key store master key made for the test run.
func testWrapper(t *testing.T) *keystore.SoftwareWrapper {
	t.Helper()
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		t.Fatal(err)
	}
	w, err := keystore.NewSoftwareWrapper(k)
	if err != nil {
		t.Fatal(err)
	}
	return w
}
