package controlplane

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"ota-platform/internal/pipeline"
)

// Rules on when a campaign sends: its send window, and the second person who
// approves it before it starts.

// setCampaignSendWindow: PUT /campaigns/:id/send-window {send_window: {start,
// end, time_zone, days} | null}. A running campaign follows the new window
// within 2 seconds; SMS already sent are not affected.
func (a *API) setCampaignSendWindow(c *gin.Context) {
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	var req struct {
		SendWindow json.RawMessage `json:"send_window"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		a.fail(c, errBadRequest("The body must be JSON with send_window ({start, end, time_zone, days}, or null to send at any time)."))
		return
	}
	win, err := pipeline.ParseSendWindow(req.SendWindow)
	if err != nil {
		a.fail(c, errInvalid("%s", err.Error()))
		return
	}
	var stored any
	if win != nil {
		stored = win.JSON()
	}
	ctx := c.Request.Context()
	var before *pipeline.SendWindow
	err = a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		camp, err := lockCampaign(ctx, tx, id)
		if err != nil {
			return err
		}
		if !slices.Contains(throttleStatuses, camp.Status) {
			return errConflict("The campaign is %s; the send window changes only before or while it runs.", camp.Status)
		}
		before, _ = pipeline.ParseSendWindow(camp.SendWindow)
		return setStatus(ctx, tx, id, map[string]any{"send_window": stored})
	})
	if err != nil {
		a.fail(c, err)
		return
	}
	a.windows.Set(id.String(), win)
	auditObject(c, "campaign", id.String(), "Send window "+windowText(before)+" → "+windowText(win))
	v, err := a.campaignDetail(ctx, id)
	if err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, v)
}

// approveCampaign: POST /campaigns/:id/approve. When the engine's
// start_approval setting asks for it, a campaign starts (by hand or at its
// scheduled time) only once a second person approved it: a named user (not
// an API key) other than the one who created it.
func (a *API) approveCampaign(c *gin.Context) {
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	p := currentPrincipal(c)
	if p.Kind != kindUser && p.Kind != kindConsole {
		a.fail(c, newError(http.StatusForbidden, "Approval needs a person who signed in; an API key cannot approve a campaign."))
		return
	}
	ctx := c.Request.Context()
	policy, err := a.approvalPolicy(ctx)
	if err != nil {
		a.fail(c, err)
		return
	}
	approver := p.actor()
	var creator string
	err = a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		camp, err := lockCampaign(ctx, tx, id)
		if err != nil {
			return err
		}
		if !approvalRequired(policy, camp.CampaignType, camp.TemplateID) {
			return errConflict("This campaign does not need an approval (setting start_approval is %s).", policy)
		}
		if !slices.Contains(startableStatuses, camp.Status) {
			return errConflict("The campaign is %s; only a draft or scheduled campaign is approved.", camp.Status)
		}
		if camp.ApprovedAt != nil {
			return errConflict("%s approved this campaign already.", deref(camp.ApprovedBy))
		}
		if camp.CreatedBy != nil {
			creator = *camp.CreatedBy
		}
		// The same person signed in to the engine or through the IDNTEQ
		// console (console:<name>) is still the same person.
		if strings.TrimPrefix(creator, "console:") == strings.TrimPrefix(approver, "console:") {
			return newError(http.StatusForbidden, "You created this campaign; a second person has to approve it.")
		}
		return setStatus(ctx, tx, id, map[string]any{"approved_by": approver, "approved_at": time.Now()})
	})
	if err != nil {
		a.fail(c, err)
		return
	}
	auditObject(c, "campaign", id.String(), "Approved by "+approver+" (created by "+creator+")")
	auditDetails(c, map[string]any{"approved_by": approver, "created_by": creator})
	v, err := a.campaignDetail(ctx, id)
	if err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, v)
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
