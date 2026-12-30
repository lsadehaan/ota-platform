package controlplane

import (
	"bytes"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"ota-platform/internal/config"
	"ota-platform/internal/integration"
)

// runtimeConfig is the console's /config.json.
type runtimeConfig struct {
	ProductName string `json:"product_name"`
	SimViewURL  string `json:"sim_view_url"`
	Lab         bool   `json:"lab"`
	// MessageRetentionDays: how long the message log keeps SMS, 0 for ever
	// (engine settings, read at each request).
	MessageRetentionDays int `json:"message_retention_days"`
}

func runtimeConfigFromEnv() (runtimeConfig, error) {
	cfg := runtimeConfig{ProductName: "OTA Platform", SimViewURL: ":8811"}
	if v, ok := os.LookupEnv("OTA_PRODUCT_NAME"); ok && strings.TrimSpace(v) != "" {
		cfg.ProductName = strings.TrimSpace(v)
	}
	if v, ok := os.LookupEnv("OTA_SIM_VIEW_URL"); ok {
		cfg.SimViewURL = strings.TrimSpace(v) // empty hides the SIM view
	}
	e := &config.Env{}
	cfg.Lab = e.Bool("OTA_LAB")
	return cfg, e.Err()
}

func (a *API) getRuntimeConfig(c *gin.Context) {
	cfg := a.runtime
	if a.db != nil { // nil: a console-only router (tests)
		if s, err := loadSettings(c.Request.Context(), a.db); err == nil {
			cfg.MessageRetentionDays = s.MessageRetentionDays
		}
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, cfg)
}

// isAPIPath reports paths that never fall back to the console.
func isAPIPath(p string) bool {
	for _, prefix := range []string{"/api/", "/debug/"} {
		if strings.HasPrefix(p, prefix) {
			return true
		}
	}
	return p == "/api" || p == "/ws" || p == "/debug"
}

// basePlaceholder is the base path the console is built with (web/
// next.config.js). The engine replaces it in every text file it serves with
// the prefix the request came through: nothing when the console is opened
// directly, "/p/<instance>" behind the IDNTEQ console's proxy. One build
// works under any prefix.
const basePlaceholder = "/__ota_base__"

// webFiles serves the static console export (OTA_WEB_DIR).
type webFiles struct {
	dir   string
	mu    sync.Mutex
	cache map[string]webEntry // file and prefix -> rewritten body
}

type webEntry struct {
	mod  time.Time
	body []byte
}

func newWebFiles(dir string) *webFiles {
	return &webFiles{dir: dir, cache: map[string]webEntry{}}
}

// rewritten are the types that carry the base path, with their content type.
var rewritten = map[string]string{
	".html": "text/html; charset=utf-8",
	".js":   "text/javascript; charset=utf-8",
	".css":  "text/css; charset=utf-8",
	".txt":  "text/plain; charset=utf-8", // the router's page data of a static export
	".json": "application/json",
}

// file maps a cleaned URL path to a regular file inside the directory.
func (w *webFiles) file(rel string) (string, os.FileInfo, bool) {
	full := filepath.Join(w.dir, filepath.FromSlash(rel))
	if !strings.HasPrefix(full, filepath.Clean(w.dir)) {
		return "", nil, false
	}
	st, err := os.Stat(full)
	if err != nil || !st.Mode().IsRegular() {
		return "", nil, false
	}
	return full, st, true
}

// body is the file with the base path set to prefix.
func (w *webFiles) body(file string, st os.FileInfo, prefix string) ([]byte, error) {
	k := file + "\x00" + prefix
	w.mu.Lock()
	e, ok := w.cache[k]
	w.mu.Unlock()
	if ok && e.mod.Equal(st.ModTime()) {
		return e.body, nil
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	b = bytes.ReplaceAll(b, []byte(basePlaceholder), []byte(prefix))
	w.mu.Lock()
	if len(w.cache) > 4096 {
		w.cache = map[string]webEntry{}
	}
	w.cache[k] = webEntry{mod: st.ModTime(), body: b}
	w.mu.Unlock()
	return b, nil
}

// serveConsole serves the console for every path no route matched: /x/ is
// x/index.html, /x is x/index.html or x.html, other files as they are;
// anything else is 404.html with status 404. HTML pages asked for in embedded
// mode (X-Idnteq-Embed: 1 or ?embed=1) are marked so the console leaves out
// its own navigation.
func (a *API) serveConsole(c *gin.Context) {
	p := c.Request.URL.Path
	if a.webDir == "" || isAPIPath(p) || (c.Request.Method != http.MethodGet && c.Request.Method != http.MethodHead) {
		errorResponse(c, http.StatusNotFound, "Not found.")
		return
	}
	if strings.HasSuffix(p, "/index.html") {
		c.Redirect(http.StatusMovedPermanently, "./")
		return
	}
	clean := path.Clean("/" + p)
	var candidates []string
	if strings.HasSuffix(p, "/") {
		candidates = []string{path.Join(clean, "index.html")}
	} else {
		candidates = []string{clean, path.Join(clean, "index.html"), clean + ".html"}
	}
	for _, rel := range candidates {
		if file, st, ok := a.web.file(rel); ok {
			a.serveWebFile(c, http.StatusOK, file, st)
			return
		}
	}
	if file, st, ok := a.web.file("/404.html"); ok {
		a.serveWebFile(c, http.StatusNotFound, file, st)
		return
	}
	errorResponse(c, http.StatusNotFound, "Not found.")
}

func (a *API) serveWebFile(c *gin.Context, status int, file string, st os.FileInfo) {
	ext := strings.ToLower(filepath.Ext(file))
	ct, ok := rewritten[ext]
	if !ok {
		c.File(file)
		return
	}
	body, err := a.web.body(file, st, integration.Prefix(c.Request))
	if err != nil {
		errorResponse(c, http.StatusNotFound, "Not found.")
		return
	}
	c.Header("Vary", integration.PrefixHeader+", "+integration.EmbedHeader)
	if ext == ".html" {
		c.Header("Cache-Control", "no-cache")
		if integration.Embedded(c.Request) {
			body = bytes.Replace(body, []byte("<html"), []byte(`<html data-embedded="1"`), 1)
		}
	} else if strings.Contains(file, string(filepath.Separator)+"_next"+string(filepath.Separator)+"static"+string(filepath.Separator)) {
		c.Header("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		c.Header("Cache-Control", "no-cache")
	}
	c.Data(status, ct, body)
}
