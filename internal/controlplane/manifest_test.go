package controlplane_test

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"go.uber.org/zap"

	"ota-platform/internal/controlplane"
	"ota-platform/internal/integration"
	"ota-platform/internal/keystore"
	"ota-platform/internal/scp81"
)

func TestManifest(t *testing.T) {
	t.Setenv("OTA_INSTANCE", "ota-test")
	t.Setenv("OTA_IDENTITY_SECRET", strings.Repeat("s", 32))
	e := staticRouter(t, t.TempDir())
	r := e.request("GET", integration.ManifestPath, "", nil)
	if r.Status != http.StatusOK {
		t.Fatalf("manifest without sign-in: %d %s", r.Status, r.Raw)
	}
	if r.Body["contract"] != float64(integration.Contract) || r.Body["product"] != "ota-platform" || r.Body["instance"] != "ota-test" {
		t.Fatalf("manifest %s", r.Raw)
	}
	caps := []string{}
	for _, c := range r.Body["capabilities"].([]any) {
		caps = append(caps, c.(string))
	}
	for _, want := range []string{"metrics", "widgets", "embed", "identity"} {
		if !slices.Contains(caps, want) {
			t.Errorf("capability %s missing: %v", want, caps)
		}
	}
	if st := r.Body["stages"].([]any); len(st) != 1 || st[0] != "ota_engine" {
		t.Errorf("stages %v", st)
	}
	for _, w := range r.Body["widgets"].([]any) {
		if tag := w.(map[string]any)["tag"].(string); !strings.HasPrefix(tag, "idnteq-ota-") {
			t.Errorf("widget tag %s", tag)
		}
	}
	roles := map[string]string{}
	for _, p := range r.Body["pages"].([]any) {
		pg := p.(map[string]any)
		if path := pg["path"].(string); !strings.HasPrefix(path, "/") {
			t.Errorf("page path %s", path)
		}
		role, _ := pg["role"].(string)
		if extra, ok := pg["roles"].([]any); ok {
			for _, x := range extra {
				role += "+" + x.(string)
			}
		}
		roles[pg["path"].(string)] = role
	}
	// The management pages carry the role their API needs.
	for path, want := range map[string]string{"/settings/": "admin", "/key-rotations/": "admin+key_custodian",
		"/key-imports/": "admin+key_custodian", "/smsc/": ""} {
		if got, ok := roles[path]; !ok || got != want {
			t.Errorf("page %s: role %q (listed %v), want %q", path, got, ok, want)
		}
	}
	// SCP81 is off on this engine: no sessions page.
	if _, ok := roles["/scp81/"]; ok {
		t.Error("SCP81 sessions listed with SCP81 off")
	}
	if s := r.Raw; strings.Contains(string(s), strings.Repeat("s", 32)) {
		t.Error("secret in the manifest")
	}
}

// With SCP81 on, the manifest lists the SCP81 sessions page for every role.
func TestManifestSCP81(t *testing.T) {
	t.Setenv("API_KEY", bootstrapKey)
	t.Setenv("OTA_WEB_DIR", t.TempDir())
	log := zap.NewNop()
	api, err := controlplane.NewAPI(nil, nil, nil, nil, nil, controlplane.NewWSHub(log), log)
	if err != nil {
		t.Fatal(err)
	}
	api.SetSCP81(scp81.NewManager(&scp81.Config{}, nil, keystore.NewStore(nil, testWrapper(t), nil), nil, nil, log))
	e := &env{t: t, router: api.SetupRouter()}
	r := e.request("GET", integration.ManifestPath, "", nil)
	if r.Status != http.StatusOK {
		t.Fatalf("manifest: %d %s", r.Status, r.Raw)
	}
	found := false
	for _, p := range r.Body["pages"].([]any) {
		pg := p.(map[string]any)
		if pg["path"] == "/scp81/" {
			found = true
			if role, _ := pg["role"].(string); role != "" || pg["function"] != "sessions" {
				t.Errorf("SCP81 sessions page %v", pg)
			}
		}
	}
	if !found {
		t.Errorf("no SCP81 sessions page with SCP81 on: %s", r.Raw)
	}
}

// An engine without the web app offers metrics only: no pages, widgets or embedding.
func TestManifestHeadless(t *testing.T) {
	t.Setenv("OTA_INSTANCE", "ota-headless")
	e := staticRouter(t, "")
	r := e.request("GET", integration.ManifestPath, "", nil)
	if r.Status != http.StatusOK {
		t.Fatalf("manifest: %d %s", r.Status, r.Raw)
	}
	if caps := r.Body["capabilities"].([]any); len(caps) != 1 || caps[0] != "metrics" {
		t.Errorf("capabilities %v", caps)
	}
	if p := r.Body["pages"].([]any); len(p) != 0 {
		t.Errorf("pages %v", p)
	}
	if w := r.Body["widgets"].([]any); len(w) != 0 {
		t.Errorf("widgets %v", w)
	}
}
