package controlplane

import (
	"bytes"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
)

// runtimeConfig is the console's /config.json.
type runtimeConfig struct {
	ProductName string `json:"product_name"`
	SimViewURL  string `json:"sim_view_url"`
	Lab         bool   `json:"lab"`
}

func runtimeConfigFromEnv() runtimeConfig {
	cfg := runtimeConfig{ProductName: "OTA Platform", SimViewURL: ":8811"}
	if v, ok := os.LookupEnv("OTA_PRODUCT_NAME"); ok && strings.TrimSpace(v) != "" {
		cfg.ProductName = strings.TrimSpace(v)
	}
	if v, ok := os.LookupEnv("OTA_SIM_VIEW_URL"); ok {
		cfg.SimViewURL = strings.TrimSpace(v) // empty hides the SIM view
	}
	if v, err := strconv.ParseBool(os.Getenv("OTA_LAB")); err == nil {
		cfg.Lab = v
	}
	return cfg
}

func (a *API) getRuntimeConfig(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, a.runtime)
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

// serveConsole serves the static console export (OTA_WEB_DIR) for every path
// no route matched: /x/ is x/index.html, /x is x/index.html or x.html, other
// files as they are; anything else is 404.html with status 404.
func (a *API) serveConsole(c *gin.Context) {
	p := c.Request.URL.Path
	if a.webDir == "" || isAPIPath(p) || (c.Request.Method != http.MethodGet && c.Request.Method != http.MethodHead) {
		errorResponse(c, http.StatusNotFound, "Not found.")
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
		if file, ok := a.webFile(rel); ok {
			if embedded(c) && strings.HasSuffix(file, ".html") {
				serveEmbedded(c, file)
				return
			}
			c.File(file)
			return
		}
	}
	if file, ok := a.webFile("/404.html"); ok {
		if body, err := os.ReadFile(file); err == nil {
			c.Data(http.StatusNotFound, "text/html; charset=utf-8", body)
			return
		}
	}
	errorResponse(c, http.StatusNotFound, "Not found.")
}

// embedded reports a request from an app that frames the console (the
// X-Embedded header): its pages then leave out their own sidebar and top bar.
func embedded(c *gin.Context) bool {
	v, err := strconv.ParseBool(c.GetHeader("X-Embedded"))
	return err == nil && v
}

// serveEmbedded serves an HTML page marked as embedded for the console script.
func serveEmbedded(c *gin.Context, file string) {
	body, err := os.ReadFile(file)
	if err != nil {
		errorResponse(c, http.StatusNotFound, "Not found.")
		return
	}
	body = bytes.Replace(body, []byte("<html"), []byte(`<html data-embedded="1"`), 1)
	c.Header("Vary", "X-Embedded")
	c.Data(http.StatusOK, "text/html; charset=utf-8", body)
}

// webFile maps a cleaned URL path to a regular file inside webDir.
func (a *API) webFile(rel string) (string, bool) {
	full := filepath.Join(a.webDir, filepath.FromSlash(rel))
	if !strings.HasPrefix(full, filepath.Clean(a.webDir)) {
		return "", false
	}
	st, err := os.Stat(full)
	if err != nil || !st.Mode().IsRegular() {
		return "", false
	}
	return full, true
}
