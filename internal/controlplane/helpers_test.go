package controlplane_test

import (
	"bytes"
	"context"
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
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	migrations "ota-platform/db/migrations"
	"ota-platform/internal/controlplane"
	"ota-platform/internal/pgstore"
)

// The handler tests run against a real Postgres/TimescaleDB:
// TEST_DATABASE_URL (e.g. postgres://otaplat:...@127.0.10.25:5432/otaplat_test).
// TestMain drops the schema's own objects, applies db/migrations and each
// test truncates the tables. Without the variable the DB tests skip.

const (
	bootstrapKey = "test-bootstrap-key"
	lockID       = 74001
)

var testDB *gorm.DB

func TestMain(m *testing.M) {
	gin.SetMode(gin.TestMode)
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		os.Exit(m.Run())
	}
	os.Exit(runWithDB(m, dsn))
}

func runWithDB(m *testing.M, dsn string) int {
	ctx := context.Background()
	database, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		fmt.Fprintln(os.Stderr, "open test database:", err)
		return 1
	}
	sqlDB, err := database.DB()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer sqlDB.Close()
	// Serialize with other packages' DB tests on the same database.
	lock, err := sqlDB.Conn(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer lock.Close()
	if _, err := lock.ExecContext(ctx, "SELECT pg_advisory_lock($1)", lockID); err != nil {
		fmt.Fprintln(os.Stderr, "advisory lock:", err)
		return 1
	}
	if err := resetSchema(database); err != nil {
		fmt.Fprintln(os.Stderr, "reset schema:", err)
		return 1
	}
	testDB = database
	return m.Run()
}

// resetSchema drops the views and tables of public (not those of extensions)
// and applies the embedded migrations.
func resetSchema(database *gorm.DB) error {
	notExtension := "NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.objid = c.oid AND d.deptype = 'e')"
	var views, tables []string
	if err := database.Raw(`SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relkind = 'v' AND ` + notExtension).Scan(&views).Error; err != nil {
		return err
	}
	for _, v := range views {
		if err := database.Exec(`DROP VIEW IF EXISTS "` + v + `" CASCADE`).Error; err != nil {
			return err
		}
	}
	if err := database.Raw(`SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relkind IN ('r', 'p') AND ` + notExtension).Scan(&tables).Error; err != nil {
		return err
	}
	for _, t := range tables {
		if err := database.Exec(`DROP TABLE IF EXISTS "` + t + `" CASCADE`).Error; err != nil {
			return err
		}
	}
	files, err := migrations.UpFiles()
	if err != nil {
		return err
	}
	for _, name := range files {
		sql, err := migrations.Files.ReadFile(name)
		if err != nil {
			return err
		}
		if err := database.Exec(string(sql)).Error; err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	return nil
}

func truncateAll(t *testing.T) {
	t.Helper()
	err := testDB.Exec(`TRUNCATE profiles, applications, cards, card_counters, campaigns, campaign_commands,
		campaign_targets, cap_files, scripts, card_groups, card_group_members, campaign_shards,
		card_execution_states, sms_submission_ledger, message_history, card_leases, api_keys CASCADE`).Error
	if err != nil {
		t.Fatalf("truncate: %v", err)
	}
}

type env struct {
	t      *testing.T
	db     *gorm.DB
	svc    *controlplane.CampaignService
	router *gin.Engine
}

// newEnv gives a test a clean database and the engine's router.
func newEnv(t *testing.T) *env {
	t.Helper()
	if testDB == nil {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	truncateAll(t)
	t.Setenv("API_KEY", bootstrapKey)
	t.Setenv("OTA_WEB_DIR", "")
	log := zap.NewNop()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	hub := controlplane.NewWSHub(log)
	go hub.Run(ctx)
	qs := pgstore.NewQueryStore(testDB)
	keys := pgstore.NewCardKeyStore(testDB, log)
	svc := controlplane.NewCampaignService(testDB, pgstore.NewCoordinationStore(testDB), qs, hub, log)
	api := controlplane.NewAPI(testDB, svc, qs, keys, keys, hub, log)
	return &env{t: t, db: testDB, svc: svc, router: api.SetupRouter()}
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
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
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
		"kic_algo": "AES", "kic_mode": "AES_CBC", "kic_keyset_id": 3,
		"kid_algo": "AES", "kid_mode": "AES_CMAC", "kid_keyset_id": 3,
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

// cardBody builds a valid card; seed makes ICCID and MSISDN unique.
func (e *env) cardBody(profileID string, seed int, tag string) map[string]any {
	n := len(tag)*1000 + seed
	return map[string]any{
		"iccid":      fmt.Sprintf("89882%014d", n),
		"imsi":       "001010000000001",
		"msisdn":     fmt.Sprintf("88200%06d", n),
		"profile_id": profileID,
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
