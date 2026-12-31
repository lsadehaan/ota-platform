package controlplane_test

import (
	"archive/zip"
	"bytes"
	"net/http"
	"testing"

	"gorm.io/gorm"

	"ota-platform/internal/db"
)

func TestCAPFiles(t *testing.T) {
	e := newEnv(t)
	var file bytes.Buffer
	z := zip.NewWriter(&file)
	w, err := z.Create("com/example/javacard/Header.cap")
	if err != nil {
		t.Fatal(err)
	}
	// JCVM 6.4: tag, size, magic, versions, flags, package version, AID of 5 bytes
	_, _ = w.Write([]byte{1, 0, 15, 0xDE, 0xCA, 0xFF, 0xED, 1, 2, 0, 0, 1, 5, 0xA0, 0, 0, 0, 0x62})
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	if r := e.upload("/api/v1/caps/upload", bootstrapKey, "applet.cap", file.String()); r.Status != http.StatusCreated {
		t.Fatalf("upload: %d %s", r.Status, r.Raw)
	}
	var stored db.CAPFile
	if err := e.db.First(&stored).Error; err != nil {
		t.Fatal(err)
	}
	if stored.AID != "a000000062" {
		t.Fatalf("AID %q", stored.AID)
	}
	path := "/api/v1/caps/" + stored.ID.String()
	for _, p := range []string{"/api/v1/caps", path} {
		if r := e.must(http.StatusOK, "GET", p, nil); !bytes.Contains([]byte(r.Raw), []byte(`"aid":"a000000062"`)) {
			t.Fatalf("GET %s: %s", p, r.Raw)
		}
	}
	e.must(http.StatusOK, "DELETE", path, nil)
	if n := e.count("SELECT count(*) FROM cap_files"); n != 0 {
		t.Fatalf("%d files left", n)
	}
}

// Every column that a model names exists after the migrations.
func TestModelsMatchTheSchema(t *testing.T) {
	e := newEnv(t)
	for _, m := range []any{db.Profile{}, db.Application{}, db.Card{}, db.CardCounter{}, db.Campaign{}, db.CampaignCommand{},
		db.CampaignTarget{}, db.CAPFile{}, db.Script{}, db.CardGroup{}, db.CardGroupMember{}, db.CardExecutionState{},
		db.CampaignStatsRow{}, db.APIKey{}, db.User{}} {
		stmt := &gorm.Statement{DB: e.db}
		if err := stmt.Parse(m); err != nil {
			t.Fatal(err)
		}
		for _, column := range stmt.Schema.DBNames {
			if e.count("SELECT count(*) FROM information_schema.columns WHERE table_schema = 'public' AND table_name = ? AND column_name = ?",
				stmt.Schema.Table, column) != 1 {
				t.Errorf("%T: no column %s in %s", m, column, stmt.Schema.Table)
			}
		}
	}
}
