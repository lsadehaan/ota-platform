package controlplane

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"ota-platform/internal/geo"
	"ota-platform/internal/keyrotation"
	"ota-platform/internal/pipeline"
)

// Engine settings an admin changes in the console (table engine_settings,
// one row): who must approve a campaign before it starts, the send window
// new campaigns get, how long the message log keeps SMS, whether the
// campaign globe runs (off by default, geo/switch.go). Every change is
// in the audit trail. The rest of the engine's configuration comes from its
// environment and is shown read-only.

// Start approval policies.
const (
	approvalOff        = "off"
	approvalKeyChanges = "key_changes" // key rotations: SCP80 key_rotation campaigns and the SCP81 PSK rotation
	approvalAll        = "all"
)

var approvalPolicies = []string{approvalOff, approvalKeyChanges, approvalAll}

type engineSettings struct {
	StartApproval          string          `gorm:"column:start_approval"`
	DefaultSendWindow      json.RawMessage `gorm:"column:default_send_window;type:jsonb"`
	MessageRetentionDays   int             `gorm:"column:message_retention_days"`
	CardStateRetentionDays int             `gorm:"column:card_state_retention_days"`
	CampaignGlobe          bool            `gorm:"column:campaign_globe"`
	UpdatedBy              *string         `gorm:"column:updated_by"`
	UpdatedAt              *time.Time      `gorm:"column:updated_at"`
	// What retention does and has done (retention.go).
	CardStateRetentionFrom  *time.Time `gorm:"column:card_state_retention_from"`
	CardStatesDeletedBefore *time.Time `gorm:"column:card_states_deleted_before"`
	MessagesDeletedBefore   *time.Time `gorm:"column:message_events_deleted_before"`
}

func (engineSettings) TableName() string { return "engine_settings" }

func loadSettings(ctx context.Context, database *gorm.DB) (engineSettings, error) {
	var s engineSettings
	if err := database.WithContext(ctx).Take(&s).Error; err != nil {
		return s, fmt.Errorf("read the engine settings: %w", err)
	}
	return s, nil
}

// keyChangeCampaign says whether a campaign changes card keys.
func keyChangeCampaign(campaignType string, templateID *string) bool {
	return campaignType == keyrotation.CampaignType || (templateID != nil && *templateID == "scp81_rotate_psk")
}

// approvalRequired says whether the policy asks a second person to approve
// the campaign before it starts.
func approvalRequired(policy, campaignType string, templateID *string) bool {
	switch policy {
	case approvalAll:
		return campaignType != keyrotation.CheckType // a key check loads no keys
	case approvalKeyChanges:
		return keyChangeCampaign(campaignType, templateID)
	}
	return false
}

// approvalPendingSQL is the condition, for the policy, that a campaign still
// needs its approval (the scheduler leaves such campaigns waiting).
func approvalPendingSQL(policy string) string {
	switch policy {
	case approvalAll:
		return "approved_at IS NULL AND campaign_type <> '" + keyrotation.CheckType + "'"
	case approvalKeyChanges:
		return "approved_at IS NULL AND (campaign_type = '" + keyrotation.CampaignType + "' OR template_id = 'scp81_rotate_psk')"
	}
	return "false"
}

type settingsView struct {
	// Changed in the console (admin).
	StartApproval          string               `json:"start_approval"`
	DefaultSendWindow      *pipeline.SendWindow `json:"default_send_window"`
	MessageRetentionDays   int                  `json:"message_retention_days"`
	CardStateRetentionDays int                  `json:"card_state_retention_days"`
	CampaignGlobe          bool                 `json:"campaign_globe"`
	UpdatedBy              *string              `json:"updated_by"`
	UpdatedAt              *time.Time           `json:"updated_at"`
	// Nothing is deleted before the first (after an upgrade that set the
	// period); what is from before the others has been deleted.
	CardStateRetentionFrom  *time.Time `json:"card_state_retention_from"`
	CardStatesDeletedBefore *time.Time `json:"card_states_deleted_before"`
	MessagesDeletedBefore   *time.Time `json:"messages_deleted_before"`
	// The SMSC link's rate cap, changed on the SMSC link page.
	SMSCRateCap *int `json:"smsc_rate_cap_sms_per_sec"`
	// From the engine's environment.
	ProductName        string     `json:"product_name"`
	SimViewURL         string     `json:"sim_view_url"`
	Lab                bool       `json:"lab"`
	Instance           string     `json:"instance"`
	Version            string     `json:"version"`
	Commit             string     `json:"commit"`
	DefaultMaxAttempts int        `json:"default_max_attempts"`
	Environment        []envEntry `json:"environment"`
}

type envEntry struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// engineEnvPrefixes are the environment variables shown on the settings
// page; secretEnv names are never shown.
var engineEnvPrefixes = []string{"ENGINE_", "PLANNER_", "CAMPAIGN_", "SMPP_", "OTA_", "SCP81_", "OTEL_", "ALLOWED_ORIGINS"}

func secretEnv(name string) bool {
	for _, w := range []string{"PASSWORD", "SECRET", "KEY", "TOKEN", "CREDENTIAL", "DATABASE_URL", "DSN"} {
		if strings.Contains(name, w) {
			return true
		}
	}
	return false
}

// engineEnvironment is the engine's configuration from its environment, by
// name, without secrets.
func engineEnvironment() []envEntry {
	var out []envEntry
	for _, kv := range os.Environ() {
		name, value, _ := strings.Cut(kv, "=")
		if secretEnv(name) || !slices.ContainsFunc(engineEnvPrefixes, func(p string) bool { return strings.HasPrefix(name, p) }) {
			continue
		}
		out = append(out, envEntry{Name: name, Value: value})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (a *API) settingsView(ctx context.Context) (settingsView, error) {
	s, err := loadSettings(ctx, a.db)
	if err != nil {
		return settingsView{}, err
	}
	win, err := pipeline.ParseSendWindow(s.DefaultSendWindow)
	if err != nil {
		return settingsView{}, err
	}
	var link smscLinkRow
	if err := a.db.WithContext(ctx).Take(&link).Error; err != nil {
		return settingsView{}, err
	}
	version, commit := buildInfo()
	return settingsView{
		StartApproval: s.StartApproval, DefaultSendWindow: win, MessageRetentionDays: s.MessageRetentionDays,
		CardStateRetentionDays: s.CardStateRetentionDays, CardStateRetentionFrom: utcPtr(s.CardStateRetentionFrom),
		CardStatesDeletedBefore: utcPtr(s.CardStatesDeletedBefore), MessagesDeletedBefore: utcPtr(s.MessagesDeletedBefore),
		CampaignGlobe: s.CampaignGlobe, UpdatedBy: s.UpdatedBy, UpdatedAt: utcPtr(s.UpdatedAt), SMSCRateCap: link.RateCap,
		ProductName: a.runtime.ProductName, SimViewURL: a.runtime.SimViewURL, Lab: a.runtime.Lab,
		Instance: a.instance, Version: version, Commit: commit, DefaultMaxAttempts: 1,
		Environment: engineEnvironment(),
	}, nil
}

// getSettings: GET /settings.
func (a *API) getSettings(c *gin.Context) {
	v, err := a.settingsView(c.Request.Context())
	if err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, v)
}

// putSettings: PUT /settings (admin) with any of start_approval,
// default_send_window (null removes it), message_retention_days,
// card_state_retention_days and campaign_globe. A new retention applies at once.
// If that deletes card results, the answer is 409 with the number of campaigns
// until the request says delete_card_results.
// turning the globe on rebuilds its projection from the current card states.
func (a *API) putSettings(c *gin.Context) {
	var req map[string]json.RawMessage
	if err := bindJSON(c, &req); err != nil {
		a.fail(c, err)
		return
	}
	ctx := c.Request.Context()
	before, err := loadSettings(ctx, a.db)
	if err != nil {
		a.fail(c, err)
		return
	}
	mayDelete := false
	if raw, ok := req["delete_card_results"]; ok {
		if json.Unmarshal(raw, &mayDelete) != nil {
			a.fail(c, errInvalid("delete_card_results must be true or false."))
			return
		}
		delete(req, "delete_card_results")
	}
	updates := map[string]any{}
	var changes []string
	for k, raw := range req {
		switch k {
		case "start_approval":
			var p string
			if json.Unmarshal(raw, &p) != nil || !slices.Contains(approvalPolicies, p) {
				a.fail(c, errInvalid("start_approval must be off, key_changes or all."))
				return
			}
			if p != before.StartApproval {
				updates["start_approval"] = p
				changes = append(changes, "start approval "+before.StartApproval+" → "+p)
			}
		case "default_send_window":
			w, err := pipeline.ParseSendWindow(raw)
			if err != nil {
				a.fail(c, errInvalid("default_send_window: %s", err.Error()))
				return
			}
			old, _ := pipeline.ParseSendWindow(before.DefaultSendWindow)
			if windowText(old) == windowText(w) {
				continue
			}
			if w == nil {
				updates["default_send_window"] = nil
			} else {
				updates["default_send_window"] = w.JSON()
			}
			changes = append(changes, "default send window "+windowText(old)+" → "+windowText(w))
		case "message_retention_days":
			var n int
			if json.Unmarshal(raw, &n) != nil || n < 0 || n > 3650 {
				a.fail(c, errInvalid("message_retention_days must be 0 (keep) to 3650."))
				return
			}
			if n != before.MessageRetentionDays {
				updates["message_retention_days"] = n
				changes = append(changes, "message retention "+retentionText(before.MessageRetentionDays)+" → "+retentionText(n))
			}
		case "card_state_retention_days":
			var n int
			if json.Unmarshal(raw, &n) != nil || n < 0 || n > 3650 {
				a.fail(c, errInvalid("card_state_retention_days must be 0 (keep) to 3650."))
				return
			}
			if n != before.CardStateRetentionDays {
				deleted, campaigns, err := resultsToDelete(a.db.WithContext(ctx), n)
				if err != nil {
					a.fail(c, err)
					return
				}
				if campaigns > 0 && !mayDelete {
					msg := fmt.Sprintf("Keeping card results for %d days deletes those of %s now.", n, campaignCount(campaigns))
					c.Set("ota.error", msg)
					c.AbortWithStatusJSON(http.StatusConflict, gin.H{"error": msg, "campaigns": campaigns, "before": deleted.UTC()})
					return
				}
				updates["card_state_retention_days"], updates["card_state_retention_from"] = n, nil
				changes = append(changes, "card state retention "+retentionText(before.CardStateRetentionDays)+" → "+retentionText(n))
			}
		case "campaign_globe":
			var on bool
			if json.Unmarshal(raw, &on) != nil {
				a.fail(c, errInvalid("campaign_globe must be true or false."))
				return
			}
			if on != before.CampaignGlobe {
				updates["campaign_globe"] = on
				changes = append(changes, "campaign globe "+onOff(before.CampaignGlobe)+" → "+onOff(on))
			}
		default:
			a.fail(c, errInvalid("%s is not a setting that can be changed here.", k))
			return
		}
	}
	if len(updates) > 0 {
		updates["updated_by"] = currentPrincipal(c).actor()
		updates["updated_at"] = time.Now()
		err := a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := tx.Model(&engineSettings{}).Where("id = 1").Updates(updates).Error; err != nil {
				return err
			}
			if on, ok := updates["campaign_globe"].(bool); ok {
				if on {
					return geo.TurnOn(ctx, tx.Statement.ConnPool)
				}
				return geo.TurnOff(ctx, tx.Statement.ConnPool)
			}
			return nil
		})
		if pe := pgError(err); pe != nil && pe.Code == "55P03" { // lock_not_available
			a.fail(c, errConflict("The campaign globe could not be switched while campaigns write card states. Try again."))
			return
		}
		if err != nil {
			a.fail(c, err)
			return
		}
		if on, ok := updates["campaign_globe"].(bool); ok && a.geo != nil {
			a.geo.Changed(on)
		}
		// The hourly job would do it as well.
		if err := ApplyRetention(ctx, a.db, a.logger); err != nil {
			a.logger.Error("old messages and card results not deleted", zap.Error(err))
		}
		sort.Strings(changes)
		auditObject(c, "settings", "engine", strings.Join(changes, "; "))
	} else {
		auditObject(c, "settings", "engine", "No change")
	}
	v, err := a.settingsView(ctx)
	if err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, v)
}

func windowText(w *pipeline.SendWindow) string {
	if w == nil {
		return "none"
	}
	return w.String()
}

func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

func retentionText(days int) string {
	if days == 0 {
		return "keep"
	}
	return strconv.Itoa(days) + " days"
}
