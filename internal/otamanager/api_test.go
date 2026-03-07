package otamanager

import (
	"bytes"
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
	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"ota-platform/internal/db"
)

func init() {
	gin.SetMode(gin.TestMode)
}

// setupTestDB creates an in-memory SQLite database with all tables.
// We use raw SQL to avoid PostgreSQL-specific DEFAULT gen_random_uuid() issues.
func setupTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	database, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		DisableForeignKeyConstraintWhenMigrating: true,
	})
	if err != nil {
		t.Fatalf("failed to open test database: %v", err)
	}

	// Create tables manually with SQLite-compatible schema (no gen_random_uuid).
	// UUIDs will be set in Go code before insert.
	tables := []string{
		`CREATE TABLE IF NOT EXISTS profiles (
			id TEXT PRIMARY KEY, name TEXT NOT NULL, max_concat_sms INTEGER NOT NULL DEFAULT 7,
			buffer_size INTEGER NOT NULL DEFAULT 180, pid INTEGER NOT NULL DEFAULT 0,
			dcs INTEGER NOT NULL DEFAULT 0, security_bytes_type TEXT NOT NULL DEFAULT 'WITH_LENGTHS_AND_UDHL',
			created_at DATETIME)`,
		`CREATE TABLE IF NOT EXISTS applications (
			id TEXT PRIMARY KEY, profile_id TEXT NOT NULL, name TEXT NOT NULL, tar BLOB NOT NULL,
			kic_algo TEXT NOT NULL DEFAULT 'DES', kic_mode TEXT NOT NULL DEFAULT 'TRIPLE_DES_CBC_2_KEYS',
			kic_keyset_id INTEGER NOT NULL DEFAULT 1, kid_algo TEXT NOT NULL DEFAULT 'DES',
			kid_mode TEXT NOT NULL DEFAULT 'TRIPLE_DES_CBC_2_KEYS', kid_keyset_id INTEGER NOT NULL DEFAULT 1,
			certification_mode TEXT NOT NULL DEFAULT 'CC', ciphered INTEGER NOT NULL DEFAULT 1,
			counter_mode TEXT NOT NULL DEFAULT 'COUNTER_REPLAY_OR_CHECK',
			por_mode TEXT NOT NULL DEFAULT 'REPLY_ALWAYS', por_protocol TEXT NOT NULL DEFAULT 'SMS_SUBMIT',
			por_ciphered INTEGER NOT NULL DEFAULT 0, por_cert_mode TEXT NOT NULL DEFAULT 'NO_SECURITY')`,
		`CREATE TABLE IF NOT EXISTS cards (
			id TEXT PRIMARY KEY, iccid TEXT NOT NULL, imsi TEXT NOT NULL, msisdn TEXT NOT NULL,
			profile_id TEXT NOT NULL, enc_key BLOB NOT NULL, auth_key BLOB NOT NULL, kek BLOB,
			status TEXT NOT NULL DEFAULT 'active', created_at DATETIME)`,
		`CREATE TABLE IF NOT EXISTS card_counters (
			card_id TEXT NOT NULL, application_id TEXT NOT NULL, counter_value INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (card_id, application_id))`,
		`CREATE TABLE IF NOT EXISTS campaigns (
			id TEXT PRIMARY KEY, name TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'pending',
			campaign_type TEXT NOT NULL DEFAULT 'script', cap_file_id TEXT, script_id TEXT,
			scheduled_at DATETIME, max_retries INTEGER NOT NULL DEFAULT 3,
			throttle_sms_per_sec INTEGER, max_concat_override INTEGER,
			started_at DATETIME, completed_at DATETIME, created_by TEXT,
			created_at DATETIME, updated_at DATETIME)`,
		`CREATE TABLE IF NOT EXISTS campaign_commands (
			id TEXT PRIMARY KEY, campaign_id TEXT NOT NULL, sequence INTEGER NOT NULL,
			application_id TEXT NOT NULL, script BLOB NOT NULL, expect_response INTEGER NOT NULL DEFAULT 1)`,
		`CREATE TABLE IF NOT EXISTS campaign_cards (
			campaign_id TEXT NOT NULL, card_id TEXT NOT NULL, current_step INTEGER NOT NULL DEFAULT 0,
			status TEXT NOT NULL DEFAULT 'pending', retry_count INTEGER NOT NULL DEFAULT 0,
			last_error TEXT, last_msg_id TEXT, updated_at DATETIME,
			PRIMARY KEY (campaign_id, card_id))`,
		`CREATE TABLE IF NOT EXISTS message_log (
			id TEXT PRIMARY KEY, campaign_id TEXT, card_id TEXT NOT NULL, direction TEXT NOT NULL,
			raw_payload BLOB NOT NULL, secured_payload BLOB, status TEXT NOT NULL DEFAULT 'created',
			smpp_message_id TEXT, counter_hex TEXT, dlr_status TEXT,
			por_status_code INTEGER, por_data BLOB, created_at DATETIME, updated_at DATETIME)`,
		`CREATE TABLE IF NOT EXISTS cap_files (
			id TEXT PRIMARY KEY, filename TEXT NOT NULL, aid TEXT NOT NULL, file_data BLOB NOT NULL,
			file_size INTEGER NOT NULL, sha256_hash TEXT NOT NULL, load_file_hex TEXT NOT NULL,
			sections TEXT NOT NULL DEFAULT '[]', uploaded_by TEXT, created_at DATETIME)`,
		`CREATE TABLE IF NOT EXISTS scripts (
			id TEXT PRIMARY KEY, name TEXT NOT NULL, description TEXT, target_tar TEXT NOT NULL,
			commands TEXT NOT NULL, command_count INTEGER NOT NULL DEFAULT 0,
			created_at DATETIME, updated_at DATETIME)`,
		`CREATE TABLE IF NOT EXISTS card_groups (
			id TEXT PRIMARY KEY, name TEXT NOT NULL, description TEXT, created_at DATETIME)`,
		`CREATE TABLE IF NOT EXISTS card_group_members (
			card_group_id TEXT NOT NULL, card_id TEXT NOT NULL,
			PRIMARY KEY (card_group_id, card_id))`,
	}

	for _, ddl := range tables {
		if err := database.Exec(ddl).Error; err != nil {
			t.Fatalf("failed to create table: %v\nSQL: %s", err, ddl)
		}
	}

	return database
}

// setupTestAPI creates a test API with a real SQLite database.
func setupTestAPI(t *testing.T) (*API, *gin.Engine) {
	t.Helper()
	database := setupTestDB(t)
	logger := zap.NewNop()
	wsHub := NewWSHub(logger)
	go wsHub.Run()
	api := NewAPI(database, nil, wsHub, logger)
	router := api.SetupRouter()
	return api, router
}

// --- Fix #4: Auth middleware tests ---

func TestAuthMiddleware_NoAPIKey_AllowsAll(t *testing.T) {
	os.Unsetenv("API_KEY")
	_, router := setupTestAPI(t)

	req := httptest.NewRequest("GET", "/api/v1/profiles", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	// Should NOT be 401 — dev mode allows unauthenticated access.
	if w.Code == http.StatusUnauthorized {
		t.Error("expected request to pass without API_KEY set, got 401")
	}
}

func TestAuthMiddleware_WithAPIKey_RejectsUnauthenticated(t *testing.T) {
	os.Setenv("API_KEY", "test-secret-key")
	defer os.Unsetenv("API_KEY")

	_, router := setupTestAPI(t)

	req := httptest.NewRequest("GET", "/api/v1/profiles", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 without auth header, got %d", w.Code)
	}
}

func TestAuthMiddleware_WithAPIKey_AcceptsValidBearer(t *testing.T) {
	os.Setenv("API_KEY", "test-secret-key")
	defer os.Unsetenv("API_KEY")

	_, router := setupTestAPI(t)

	req := httptest.NewRequest("GET", "/api/v1/profiles", nil)
	req.Header.Set("Authorization", "Bearer test-secret-key")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code == http.StatusUnauthorized {
		t.Error("expected request to pass with valid Bearer token, got 401")
	}
}

func TestAuthMiddleware_WithAPIKey_RejectsWrongBearer(t *testing.T) {
	os.Setenv("API_KEY", "test-secret-key")
	defer os.Unsetenv("API_KEY")

	_, router := setupTestAPI(t)

	req := httptest.NewRequest("GET", "/api/v1/profiles", nil)
	req.Header.Set("Authorization", "Bearer wrong-key")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 with wrong Bearer token, got %d", w.Code)
	}
}

// --- Fix #3: Profile scoping tests ---

func TestUpdateApplication_WrongProfile_Returns404(t *testing.T) {
	os.Unsetenv("API_KEY")
	api, router := setupTestAPI(t)

	// Create two profiles.
	profile1 := db.Profile{ID: uuid.New(), Name: "Profile1", MaxConcatSMS: 7, BufferSize: 180, SecurityBytesType: "WITH_LENGTHS_AND_UDHL"}
	profile2 := db.Profile{ID: uuid.New(), Name: "Profile2", MaxConcatSMS: 7, BufferSize: 180, SecurityBytesType: "WITH_LENGTHS_AND_UDHL"}
	api.db.Create(&profile1)
	api.db.Create(&profile2)

	// Create an application under profile1.
	app := db.Application{
		ID:                uuid.New(),
		ProfileID:         profile1.ID,
		Name:              "TestApp",
		TAR:               []byte{0xB0, 0x00, 0x10},
		KIcAlgo:           "DES",
		KIcMode:           "TRIPLE_DES_CBC_2_KEYS",
		KIcKeysetID:       1,
		KIdAlgo:           "DES",
		KIdMode:           "TRIPLE_DES_CBC_2_KEYS",
		KIdKeysetID:       1,
		CertificationMode: "CC",
		Ciphered:          true,
		CounterMode:       "COUNTER_REPLAY_OR_CHECK",
		PORMode:           "REPLY_ALWAYS",
		PORProtocol:       "SMS_SUBMIT",
		PORCertMode:       "NO_SECURITY",
	}
	api.db.Create(&app)

	// Try to update the application using profile2's ID — should get 404.
	body := `{"name":"HackedName"}`
	url := fmt.Sprintf("/api/v1/profiles/%s/applications/%s", profile2.ID, app.ID)
	req := httptest.NewRequest("PUT", url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("expected 404 when updating app under wrong profile, got %d", w.Code)
	}

	// Verify the app name was NOT changed.
	var reloaded db.Application
	api.db.First(&reloaded, "id = ?", app.ID)
	if reloaded.Name != "TestApp" {
		t.Errorf("application name was changed to %q despite wrong profile", reloaded.Name)
	}
}

func TestDeleteApplication_WrongProfile_Returns404(t *testing.T) {
	os.Unsetenv("API_KEY")
	api, router := setupTestAPI(t)

	profile1 := db.Profile{ID: uuid.New(), Name: "P1", MaxConcatSMS: 7, BufferSize: 180, SecurityBytesType: "WITH_LENGTHS_AND_UDHL"}
	profile2 := db.Profile{ID: uuid.New(), Name: "P2", MaxConcatSMS: 7, BufferSize: 180, SecurityBytesType: "WITH_LENGTHS_AND_UDHL"}
	api.db.Create(&profile1)
	api.db.Create(&profile2)

	app := db.Application{
		ID:                uuid.New(),
		ProfileID:         profile1.ID,
		Name:              "ToDelete",
		TAR:               []byte{0xB0, 0x00, 0x10},
		KIcAlgo:           "DES",
		KIcMode:           "TRIPLE_DES_CBC_2_KEYS",
		KIcKeysetID:       1,
		KIdAlgo:           "DES",
		KIdMode:           "TRIPLE_DES_CBC_2_KEYS",
		KIdKeysetID:       1,
		CertificationMode: "CC",
		Ciphered:          true,
		CounterMode:       "COUNTER_REPLAY_OR_CHECK",
		PORMode:           "REPLY_ALWAYS",
		PORProtocol:       "SMS_SUBMIT",
		PORCertMode:       "NO_SECURITY",
	}
	api.db.Create(&app)

	// Try to delete the application using profile2's ID — should get 404.
	url := fmt.Sprintf("/api/v1/profiles/%s/applications/%s", profile2.ID, app.ID)
	req := httptest.NewRequest("DELETE", url, nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("expected 404 when deleting app under wrong profile, got %d", w.Code)
	}

	// Verify app still exists.
	var count int64
	api.db.Model(&db.Application{}).Where("id = ?", app.ID).Count(&count)
	if count != 1 {
		t.Error("application was deleted despite wrong profile ID")
	}
}

func TestUpdateApplication_CorrectProfile_Succeeds(t *testing.T) {
	os.Unsetenv("API_KEY")
	api, router := setupTestAPI(t)

	profile := db.Profile{ID: uuid.New(), Name: "CorrectProfile", MaxConcatSMS: 7, BufferSize: 180, SecurityBytesType: "WITH_LENGTHS_AND_UDHL"}
	api.db.Create(&profile)

	app := db.Application{
		ID:                uuid.New(),
		ProfileID:         profile.ID,
		Name:              "OriginalName",
		TAR:               []byte{0xB0, 0x00, 0x10},
		KIcAlgo:           "DES",
		KIcMode:           "TRIPLE_DES_CBC_2_KEYS",
		KIcKeysetID:       1,
		KIdAlgo:           "DES",
		KIdMode:           "TRIPLE_DES_CBC_2_KEYS",
		KIdKeysetID:       1,
		CertificationMode: "CC",
		Ciphered:          true,
		CounterMode:       "COUNTER_REPLAY_OR_CHECK",
		PORMode:           "REPLY_ALWAYS",
		PORProtocol:       "SMS_SUBMIT",
		PORCertMode:       "NO_SECURITY",
	}
	api.db.Create(&app)

	body := `{"name":"UpdatedName"}`
	url := fmt.Sprintf("/api/v1/profiles/%s/applications/%s", profile.ID, app.ID)
	req := httptest.NewRequest("PUT", url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected 200 when updating app under correct profile, got %d", w.Code)
	}

	var reloaded db.Application
	api.db.First(&reloaded, "id = ?", app.ID)
	if reloaded.Name != "UpdatedName" {
		t.Errorf("expected name 'UpdatedName', got %q", reloaded.Name)
	}
}

// --- Fix #6: CAP upload size limit tests ---

func TestUploadCAPFile_ExceedsSizeLimit_Returns413(t *testing.T) {
	os.Unsetenv("API_KEY")
	_, router := setupTestAPI(t)

	// Create a multipart request with a file exceeding 10 MB.
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	part, err := writer.CreateFormFile("file", "huge.cap")
	if err != nil {
		t.Fatal(err)
	}
	// Write 10 MB + 1 byte.
	const oversized = 10*1024*1024 + 1
	data := make([]byte, oversized)
	if _, err := part.Write(data); err != nil {
		t.Fatal(err)
	}
	writer.Close()

	req := httptest.NewRequest("POST", "/api/v1/caps/upload", &buf)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("expected 413 for oversized CAP, got %d", w.Code)
	}
}

// --- Fix #4: WebSocket origin validation tests ---

func TestWebSocketCheckOrigin_DefaultAllowsLocalhost(t *testing.T) {
	os.Unsetenv("ALLOWED_ORIGINS")

	req := httptest.NewRequest("GET", "/ws", nil)
	req.Header.Set("Origin", "http://localhost:3000")

	if !upgrader.CheckOrigin(req) {
		t.Error("expected localhost:3000 to be allowed by default")
	}
}

func TestWebSocketCheckOrigin_DefaultRejectsOther(t *testing.T) {
	os.Unsetenv("ALLOWED_ORIGINS")

	req := httptest.NewRequest("GET", "/ws", nil)
	req.Header.Set("Origin", "http://evil.example.com")

	if upgrader.CheckOrigin(req) {
		t.Error("expected evil.example.com to be rejected by default")
	}
}

func TestWebSocketCheckOrigin_NoOriginHeader_Allowed(t *testing.T) {
	os.Unsetenv("ALLOWED_ORIGINS")

	req := httptest.NewRequest("GET", "/ws", nil)
	// No Origin header set.

	if !upgrader.CheckOrigin(req) {
		t.Error("expected request without Origin header to be allowed")
	}
}

func TestWebSocketCheckOrigin_CustomAllowedOrigins(t *testing.T) {
	os.Setenv("ALLOWED_ORIGINS", "https://app.example.com,https://admin.example.com")
	defer os.Unsetenv("ALLOWED_ORIGINS")

	tests := []struct {
		origin string
		want   bool
	}{
		{"https://app.example.com", true},
		{"https://admin.example.com", true},
		{"http://localhost:3000", false}, // not in custom list
		{"https://evil.com", false},
	}

	for _, tt := range tests {
		req := httptest.NewRequest("GET", "/ws", nil)
		req.Header.Set("Origin", tt.origin)
		got := upgrader.CheckOrigin(req)
		if got != tt.want {
			t.Errorf("origin %q: got %v, want %v", tt.origin, got, tt.want)
		}
	}
}

// --- Outbox-based campaign start tests ---

func TestStartCampaign_CreatesOutboxRows(t *testing.T) {
	database := setupTestDB(t)
	// Add outbox table for this test
	database.Exec(`CREATE TABLE IF NOT EXISTS outbox (
		id TEXT PRIMARY KEY, topic TEXT NOT NULL, key TEXT NOT NULL,
		payload BLOB NOT NULL, published INTEGER NOT NULL DEFAULT 0, created_at DATETIME)`)

	logger := zap.NewNop()
	wsHub := NewWSHub(logger)
	go wsHub.Run()

	cs := NewCampaignService(database, nil, wsHub, logger)

	// Create profile, app, campaign with 3 cards.
	profileID := uuid.New()
	database.Create(&db.Profile{ID: profileID, Name: "TestProfile", MaxConcatSMS: 7, BufferSize: 180, SecurityBytesType: "WITH_LENGTHS_AND_UDHL"})

	appID := uuid.New()
	database.Create(&db.Application{ID: appID, ProfileID: profileID, Name: "App1", TAR: []byte{0xB0, 0x00, 0x10},
		KIcAlgo: "DES", KIcMode: "TRIPLE_DES_CBC_2_KEYS", KIcKeysetID: 1,
		KIdAlgo: "DES", KIdMode: "TRIPLE_DES_CBC_2_KEYS", KIdKeysetID: 1,
		CertificationMode: "CC", Ciphered: true, CounterMode: "COUNTER_REPLAY_OR_CHECK",
		PORMode: "REPLY_ALWAYS", PORProtocol: "SMS_SUBMIT", PORCertMode: "NO_SECURITY",
	})

	campaignID := uuid.New()
	database.Create(&db.Campaign{ID: campaignID, Name: "TestCampaign", Status: "pending", MaxRetries: 3})
	database.Create(&db.CampaignCommand{ID: uuid.New(), CampaignID: campaignID, Sequence: 0, ApplicationID: appID, Script: []byte{0xA0, 0xA4}, ExpectResponse: false})

	cardIDs := make([]uuid.UUID, 3)
	for i := 0; i < 3; i++ {
		cardIDs[i] = uuid.New()
		database.Create(&db.Card{ID: cardIDs[i], ICCID: fmt.Sprintf("ICC%d", i), IMSI: fmt.Sprintf("IMSI%d", i),
			MSISDN: fmt.Sprintf("+100000000%d", i), ProfileID: profileID, EncKey: make([]byte, 16), AuthKey: make([]byte, 16), Status: "active"})
		database.Create(&db.CampaignCard{CampaignID: campaignID, CardID: cardIDs[i], Status: "pending"})
	}

	// Start campaign (uses outbox pattern — no Kafka needed)
	err := cs.StartCampaign(t.Context(), campaignID)
	if err != nil {
		t.Fatalf("StartCampaign failed: %v", err)
	}

	// Verify campaign status changed to running.
	var campaign db.Campaign
	database.First(&campaign, "id = ?", campaignID)
	if campaign.Status != "running" {
		t.Errorf("expected campaign status 'running', got %q", campaign.Status)
	}

	// Verify outbox rows were created for each card.
	var outboxCount int64
	database.Table("outbox").Where("topic = ?", "card-events").Count(&outboxCount)
	if outboxCount != 3 {
		t.Errorf("expected 3 outbox rows, got %d", outboxCount)
	}

	// Verify cards were marked as activating.
	var activatingCount int64
	database.Model(&db.CampaignCard{}).Where("campaign_id = ? AND status = ?", campaignID, "activating").Count(&activatingCount)
	if activatingCount != 3 {
		t.Errorf("expected 3 activating cards, got %d", activatingCount)
	}
}

// --- Fix #5: CounterHex in MessageLog ---

func TestMessageLogCounterHexField(t *testing.T) {
	database := setupTestDB(t)

	counterHex := "0000000001"
	msgLog := db.MessageLog{
		ID:         uuid.New(),
		CardID:     uuid.New(),
		Direction:  "MT",
		RawPayload: []byte{0x00},
		CounterHex: &counterHex,
		Status:     "sent",
	}

	if err := database.Create(&msgLog).Error; err != nil {
		t.Fatalf("failed to create message log with counter_hex: %v", err)
	}

	// Query by counter_hex.
	var found db.MessageLog
	err := database.Where("counter_hex = ? AND direction = ?", counterHex, "MT").First(&found).Error
	if err != nil {
		t.Fatalf("failed to find message log by counter_hex: %v", err)
	}

	if found.ID != msgLog.ID {
		t.Errorf("expected ID %s, got %s", msgLog.ID, found.ID)
	}
	if found.CounterHex == nil || *found.CounterHex != counterHex {
		t.Errorf("expected counter_hex %q, got %v", counterHex, found.CounterHex)
	}
}

// Helper to parse JSON response body.
func parseJSON(t *testing.T, body io.Reader) map[string]interface{} {
	t.Helper()
	var result map[string]interface{}
	if err := json.NewDecoder(body).Decode(&result); err != nil {
		t.Fatalf("failed to parse JSON response: %v", err)
	}
	return result
}
