package controlplane

import (
	"net/http"
	"runtime/debug"
	"slices"
	"sync"

	"github.com/gin-gonic/gin"

	"ota-platform/internal/integration"
	"ota-platform/internal/stagemetrics"
)

// manifestPages are the engine's pages by function (integration contract,
// section 1). Paths are relative to the engine's base URL.
var manifestPages = []integration.Page{
	{Function: "dashboard", Label: "Dashboard", Path: "/"},
	{Function: "campaigns", Label: "Campaigns", Path: "/campaigns/"},
	{Function: "globe", Label: "Campaign globe", Path: "/globe/"},
	{Function: "cards", Label: "Cards", Path: "/cards/"},
	{Function: "profiles", Label: "Profiles", Path: "/profiles/"},
	{Function: "scripts", Label: "Scripts", Path: "/scripts/"},
	{Function: "caps", Label: "CAP files", Path: "/caps/"},
	{Function: "keys", Label: "Key imports", Path: "/key-imports/", Role: "admin", Roles: []string{RoleKeyCustodian}},
	{Function: "key_rotation", Label: "Key rotation", Path: "/key-rotations/", Role: "admin", Roles: []string{RoleKeyCustodian}},
	{Function: "logs", Label: "Messages", Path: "/monitoring/messages/"},
	{Function: "sessions", Label: "SCP81 sessions", Path: "/scp81/"},
	{Function: "links", Label: "SMSC link", Path: "/smsc/"},
	{Function: "health", Label: "System", Path: "/monitoring/health/"},
	{Function: "settings", Label: "Settings", Path: "/settings/", Role: "admin"},
	{Function: "users", Label: "Users and API keys", Path: "/access/", Role: "admin"},
	{Function: "audit", Label: "Audit trail", Path: "/audit/", Role: "admin"},
}

// offeredPages lists the pages this engine offers: the SCP81 sessions only when SCP81 is on.
func (a *API) offeredPages() []integration.Page {
	if a.scp81 != nil {
		return manifestPages
	}
	return slices.DeleteFunc(slices.Clone(manifestPages), func(p integration.Page) bool { return p.Function == "sessions" })
}

// manifestWidgets are the custom elements in /ui/widgets.js.
var manifestWidgets = []integration.Widget{
	{Tag: "idnteq-ota-campaign-overview", Name: "Campaign", Size: "medium", Attributes: []string{"base", "instance", "campaign", "simulation"}},
	{Tag: "idnteq-ota-campaign-globe", Name: "Campaign globe", Size: "wide", Attributes: []string{"base", "instance", "campaign", "simulation"}},
}

var buildInfo = sync.OnceValues(func() (version, commit string) {
	version = "dev"
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return
	}
	if v := bi.Main.Version; v != "" && v != "(devel)" {
		version = v
	}
	for _, s := range bi.Settings {
		if s.Key == "vcs.revision" && len(s.Value) >= 7 {
			commit = s.Value[:7]
		}
	}
	return
})

// getManifest serves /.well-known/idnteq.json, without sign-in. An engine without the
// web app (no OTA_WEB_DIR) has no pages and no widgets to offer.
func (a *API) getManifest(c *gin.Context) {
	version, commit := buildInfo()
	caps := []string{"metrics"}
	pages, widgets := []integration.Page{}, []integration.Widget{}
	if a.webDir != "" {
		caps = append(caps, "widgets", "embed")
		pages, widgets = a.offeredPages(), manifestWidgets
	}
	if a.identity.Enabled() {
		caps = append(caps, "identity")
	}
	// The globe page and widget stay listed: while the globe is off they say so.
	if a.geo != nil && a.geo.Enabled() {
		caps = append(caps, "campaign_globe")
	}
	c.Header("Cache-Control", "no-cache")
	c.JSON(http.StatusOK, integration.Manifest{
		Contract:     integration.Contract,
		Product:      "ota-platform",
		Name:         a.runtime.ProductName,
		Version:      version,
		Commit:       commit,
		Instance:     a.instance,
		Stages:       []string{stagemetrics.Stage},
		Capabilities: caps,
		Pages:        pages,
		Widgets:      widgets,
	})
}
