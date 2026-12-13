package controlplane_test

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"ota-platform/internal/integration"
)

func TestManifest(t *testing.T) {
	t.Setenv("OTA_INSTANCE", "ota-test")
	t.Setenv("OTA_IDENTITY_SECRET", strings.Repeat("s", 32))
	e := newEnv(t)
	r := e.request("GET", integration.ManifestPath, "", nil)
	if r.Status != http.StatusOK {
		t.Fatalf("manifest without sign-in: %d %s", r.Status, r.Raw)
	}
	if r.Body["contract"] != float64(1) || r.Body["product"] != "ota-platform" || r.Body["instance"] != "ota-test" {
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
	for _, p := range r.Body["pages"].([]any) {
		if path := p.(map[string]any)["path"].(string); !strings.HasPrefix(path, "/") {
			t.Errorf("page path %s", path)
		}
	}
	if s := r.Raw; strings.Contains(string(s), strings.Repeat("s", 32)) {
		t.Error("secret in the manifest")
	}
}
