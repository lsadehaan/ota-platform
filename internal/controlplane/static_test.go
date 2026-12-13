package controlplane_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"go.uber.org/zap"

	"ota-platform/internal/controlplane"
)

// The console and /config.json need no database.
func staticRouter(t *testing.T, webDir string) *env {
	t.Helper()
	t.Setenv("API_KEY", bootstrapKey)
	t.Setenv("OTA_WEB_DIR", webDir)
	log := zap.NewNop()
	api, err := controlplane.NewAPI(nil, nil, nil, nil, nil, controlplane.NewWSHub(log), log)
	if err != nil {
		t.Fatal(err)
	}
	return &env{t: t, router: api.SetupRouter()}
}

func writeFile(t *testing.T, dir, rel, content string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestStaticConsole(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "index.html", "home")
	writeFile(t, dir, "cards/index.html", "cards page")
	writeFile(t, dir, "_next/static/app.js", "js")
	writeFile(t, dir, "404.html", "not here")
	writeFile(t, filepath.Dir(dir), "secret.txt", "secret")
	e := staticRouter(t, dir)

	for path, want := range map[string]struct {
		status int
		body   string
	}{
		"/":                    {200, "home"},
		"/index.html":          {301, ""},
		"/cards/":              {200, "cards page"},
		"/cards":               {200, "cards page"},
		"/cards/?id=1":         {200, "cards page"},
		"/_next/static/app.js": {200, "js"},
		"/nope/":               {404, "not here"},
		"/_next":               {404, "not here"},
		"/../secret.txt":       {404, "not here"},
	} {
		r := e.serve(httptest.NewRequest("GET", path, nil))
		if r.Status != want.status || (want.body != "" && string(r.Raw) != want.body) {
			t.Errorf("GET %s: %d %q, want %d %q", path, r.Status, r.Raw, want.status, want.body)
		}
	}
	// API paths never fall back to the console.
	if r := e.serve(httptest.NewRequest("GET", "/api/v1/nope", nil)); r.Status != 404 || r.errText() == "" {
		t.Errorf("unknown API path: %d %s", r.Status, r.Raw)
	}
	if r := e.serve(httptest.NewRequest("POST", "/cards/", nil)); r.Status != 404 {
		t.Errorf("POST console path: %d", r.Status)
	}
	if r := e.serve(httptest.NewRequest("GET", "/healthz", nil)); r.Status != 200 {
		t.Errorf("healthz: %d", r.Status)
	}
	if r := e.serve(httptest.NewRequest("GET", "/api/v1/me", nil)); r.Status != http.StatusUnauthorized {
		t.Errorf("API without key: %d", r.Status)
	}
}

// A page asked for by an app that frames the console is marked as embedded;
// other files are served as they are.
func TestStaticEmbedded(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "globe/index.html", `<!DOCTYPE html><html lang="en"><body>globe</body></html>`)
	writeFile(t, dir, "ui/widgets.js", "js <html")
	e := staticRouter(t, dir)
	get := func(path string, embedded bool) string {
		req := httptest.NewRequest("GET", path, nil)
		if embedded {
			req.Header.Set("X-Idnteq-Embed", "1")
		}
		r := e.serve(req)
		if r.Status != 200 {
			t.Fatalf("GET %s: %d", path, r.Status)
		}
		return string(r.Raw)
	}
	if got := get("/globe/", true); got != `<!DOCTYPE html><html data-embedded="1" lang="en"><body>globe</body></html>` {
		t.Errorf("embedded page: %s", got)
	}
	if got := get("/globe/", false); got != `<!DOCTYPE html><html lang="en"><body>globe</body></html>` {
		t.Errorf("page: %s", got)
	}
	if got := get("/ui/widgets.js", true); got != "js <html" {
		t.Errorf("script: %s", got)
	}
	if got := get("/globe/?embed=1", false); got != `<!DOCTYPE html><html data-embedded="1" lang="en"><body>globe</body></html>` {
		t.Errorf("?embed=1: %s", got)
	}
}

// The console is built with the base path /__ota_base__; the engine sets it
// to the prefix the request came through.
func TestStaticPrefix(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "index.html", `<script src="/__ota_base__/_next/static/a.js"></script>`)
	writeFile(t, dir, "_next/static/a.js", `fetch("/__ota_base__/api/v1/me")`)
	writeFile(t, dir, "favicon.ico", `/__ota_base__`)
	e := staticRouter(t, dir)
	get := func(path, prefix string) string {
		req := httptest.NewRequest("GET", path, nil)
		if prefix != "" {
			req.Header.Set("X-Forwarded-Prefix", prefix)
		}
		r := e.serve(req)
		if r.Status != 200 {
			t.Fatalf("GET %s: %d", path, r.Status)
		}
		return string(r.Raw)
	}
	for _, c := range []struct{ path, prefix, want string }{
		{"/", "", `<script src="/_next/static/a.js"></script>`},
		{"/", "/p/otaplat", `<script src="/p/otaplat/_next/static/a.js"></script>`},
		{"/", "/p/otaplat/", `<script src="/p/otaplat/_next/static/a.js"></script>`},
		{"/", `/p/"><script>`, `<script src="/_next/static/a.js"></script>`},
		{"/_next/static/a.js", "/p/ota1", `fetch("/p/ota1/api/v1/me")`},
		{"/favicon.ico", "/p/ota1", `/__ota_base__`},
	} {
		if got := get(c.path, c.prefix); got != c.want {
			t.Errorf("GET %s under %q: %s, want %s", c.path, c.prefix, got, c.want)
		}
	}
}

func TestRuntimeConfig(t *testing.T) {
	t.Setenv("OTA_PRODUCT_NAME", "")
	for _, k := range []string{"OTA_PRODUCT_NAME", "OTA_SIM_VIEW_URL", "OTA_LAB"} {
		if err := os.Unsetenv(k); err != nil {
			t.Fatal(err)
		}
	}
	cfg := staticRouter(t, "").serve(httptest.NewRequest("GET", "/config.json", nil))
	if cfg.Status != 200 || cfg.Body["product_name"] != "OTA Platform" || cfg.Body["sim_view_url"] != ":8811" || cfg.Body["lab"] != false {
		t.Fatalf("defaults: %d %s", cfg.Status, cfg.Raw)
	}
	t.Setenv("OTA_PRODUCT_NAME", "Lab OTA")
	t.Setenv("OTA_SIM_VIEW_URL", "")
	t.Setenv("OTA_LAB", "true")
	cfg = staticRouter(t, "").serve(httptest.NewRequest("GET", "/config.json", nil))
	if cfg.Body["product_name"] != "Lab OTA" || cfg.Body["sim_view_url"] != "" || cfg.Body["lab"] != true {
		t.Fatalf("from env: %s", cfg.Raw)
	}
	// Without OTA_WEB_DIR unknown paths are a JSON 404.
	if r := staticRouter(t, "").serve(httptest.NewRequest("GET", "/cards/", nil)); r.Status != 404 || r.errText() == "" {
		t.Fatalf("no web dir: %d %s", r.Status, r.Raw)
	}
}
