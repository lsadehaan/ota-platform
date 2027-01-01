package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"ota-platform/internal/db"
	"ota-platform/internal/keyrotation"
	"ota-platform/internal/pipeline"
	"ota-platform/internal/store"
	"ota-platform/pkg/rfm"
)

// ---- views ----

type campaignStatsView struct {
	Total           int64   `json:"total"`
	Pending         int64   `json:"pending"`
	Queued          int64   `json:"queued"`
	InProgress      int64   `json:"in_progress"`
	Completed       int64   `json:"completed"`
	Failed          int64   `json:"failed"`
	Unknown         int64   `json:"unknown"`
	Skipped         int64   `json:"skipped"`
	ProgressPercent float64 `json:"progress_percent"`
}

func statsView(s store.CampaignStats) campaignStatsView {
	v := campaignStatsView{Total: s.Total, Pending: s.Pending, Queued: s.Queued, InProgress: s.InProgress,
		Completed: s.Completed, Failed: s.Failed, Unknown: s.Unknown, Skipped: s.Skipped}
	if s.Total > 0 {
		v.ProgressPercent = math.Round(float64(s.Completed+s.Failed+s.Unknown+s.Skipped)/float64(s.Total)*1000) / 10
	}
	return v
}

type commandView struct {
	Sequence        int       `json:"sequence"`
	ApplicationID   uuid.UUID `json:"application_id"`
	ApplicationName string    `json:"application_name"`
	TAR             string    `json:"tar"`
	ScriptHex       string    `json:"script_hex"`
	ExpectResponse  bool      `json:"expect_response"`
}

type campaignView struct {
	ID                uuid.UUID       `json:"id"`
	Name              string          `json:"name"`
	Status            string          `json:"status"`
	CampaignType      string          `json:"campaign_type"`
	TemplateID        *string         `json:"template_id"`
	TemplateParams    json.RawMessage `json:"template_params"`
	Summary           string          `json:"summary"`
	MaxAttempts       int             `json:"max_attempts"`
	ThrottleSMSPerSec *int            `json:"throttle_sms_per_sec"`
	ScheduledAt       *time.Time      `json:"scheduled_at"`
	StartedAt         *time.Time      `json:"started_at"`
	CompletedAt       *time.Time      `json:"completed_at"`
	CreatedAt         time.Time       `json:"created_at"`
	UpdatedAt         time.Time       `json:"updated_at"`
	CreatedBy         *string         `json:"created_by"`
	// SendWindow: when the campaign may send (null: any time), whether it is
	// open now and when that changes.
	SendWindow          *pipeline.SendWindow `json:"send_window"`
	SendWindowOpen      *bool                `json:"send_window_open"`
	SendWindowChangesAt *time.Time           `json:"send_window_changes_at"`
	// Second-person approval before start (engine setting start_approval).
	ApprovalRequired bool       `json:"approval_required"`
	ApprovedBy       *string    `json:"approved_by"`
	ApprovedAt       *time.Time `json:"approved_at"`
	// The result of each card is kept for a time (engine setting
	// card_state_retention_days); the campaign and its stats stay.
	// CardResultsUntil: not deleted before then; null if unfinished, for ever
	// or gone. MessagesDeletedBefore: set if some of its SMS are gone.
	CardResultsDeleted    bool              `json:"card_results_deleted"`
	CardResultsUntil      *time.Time        `json:"card_results_until"`
	MessagesDeletedBefore *time.Time        `json:"messages_deleted_before"`
	Stats                 campaignStatsView `json:"stats"`
	Commands              []commandView     `json:"commands,omitempty"`
	// Of one running campaign only. HeldBy: why its SMS wait at the engine now,
	// smsc_load, no_load_signal or "". WaitingForPhone: cards whose SMS the
	// SMSC keeps because the phone could not be reached.
	HeldBy          string `json:"held_by,omitempty"`
	WaitingForPhone int    `json:"waiting_for_phone,omitempty"`
}

func newCampaignView(camp db.Campaign, stats store.CampaignStats, settings engineSettings) campaignView {
	params := camp.TemplateParams
	if len(params) == 0 {
		params = json.RawMessage("null")
	}
	v := campaignView{
		ID: camp.ID, Name: camp.Name, Status: camp.Status, CampaignType: camp.CampaignType,
		TemplateID: camp.TemplateID, TemplateParams: params, Summary: camp.Summary,
		MaxAttempts: camp.MaxAttempts, ThrottleSMSPerSec: camp.ThrottleSMSPerSec,
		ScheduledAt: utcPtr(camp.ScheduledAt), StartedAt: utcPtr(camp.StartedAt), CompletedAt: utcPtr(camp.CompletedAt),
		CreatedAt: camp.CreatedAt.UTC(), UpdatedAt: camp.UpdatedAt.UTC(), CreatedBy: camp.CreatedBy,
		ApprovalRequired: approvalRequired(settings.StartApproval, camp.CampaignType, camp.TemplateID),
		ApprovedBy:       camp.ApprovedBy, ApprovedAt: utcPtr(camp.ApprovedAt),
		Stats: statsView(stats),
	}
	if stats.Total > 0 {
		start := camp.CreatedAt
		if camp.StartedAt != nil {
			start = *camp.StartedAt
		}
		v.CardResultsDeleted = camp.CardResultsDeletedAt != nil
		if deletedFrom(start, settings.MessagesDeletedBefore) {
			v.MessagesDeletedBefore = utcPtr(settings.MessagesDeletedBefore)
		}
		if days := settings.CardStateRetentionDays; days > 0 && camp.CompletedAt != nil && !v.CardResultsDeleted {
			until := camp.CompletedAt.AddDate(0, 0, days)
			if from := settings.CardStateRetentionFrom; from != nil && from.After(until) {
				until = *from
			}
			v.CardResultsUntil = utcPtr(&until)
		}
	}
	// A window that no longer parses is shown as none; the engine logs it.
	if w, err := pipeline.ParseSendWindow(camp.SendWindow); err == nil && w != nil {
		open, next := w.State(time.Now())
		next = next.UTC()
		v.SendWindow, v.SendWindowOpen, v.SendWindowChangesAt = w, &open, &next
	}
	return v
}

// approvalPolicy is the engine's start_approval setting.
func (a *API) approvalPolicy(ctx context.Context) (string, error) {
	s, err := loadSettings(ctx, a.db)
	return s.StartApproval, err
}

// campaignDetail loads a campaign with its stats and commands.
func (a *API) campaignDetail(ctx context.Context, id uuid.UUID) (campaignView, error) {
	var camp db.Campaign
	if err := a.db.WithContext(ctx).First(&camp, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return campaignView{}, errNotFound("No campaign with this ID.")
		}
		return campaignView{}, err
	}
	stats, err := a.query.CampaignStats(ctx, id)
	if err != nil {
		return campaignView{}, err
	}
	cmds, err := loadCommands(ctx, a.db, id)
	if err != nil {
		return campaignView{}, err
	}
	settings, err := loadSettings(ctx, a.db)
	if err != nil {
		return campaignView{}, err
	}
	v := newCampaignView(camp, stats, settings)
	v.Commands = make([]commandView, 0, len(cmds))
	for _, cmd := range cmds {
		v.Commands = append(v.Commands, commandView{
			Sequence: cmd.Sequence, ApplicationID: cmd.ApplicationID, ApplicationName: cmd.Application.Name,
			TAR: lowerHex(cmd.Application.TAR), ScriptHex: lowerHex(cmd.Script), ExpectResponse: cmd.ExpectResponse,
		})
	}
	if camp.Status == "running" {
		st := a.state(ctx)
		if st.LimitedBy == pipeline.HeldByLoad || st.LimitedBy == pipeline.HeldByNoSignal {
			v.HeldBy = st.LimitedBy
		}
		v.WaitingForPhone = st.WaitingForPhone[id.String()]
	}
	return v, nil
}

// campaignCardStatuses are the statuses a card can have in a campaign
// (card_states.status).
var campaignCardStatuses = []string{
	"pending", "queued", "awaiting_dlr", "awaiting_por",
	// SCP81: trigger delivered, waiting for the card's TLS connection; admin
	// session running.
	"awaiting_session", "in_session",
	"completed", "failed",
	// The command may have run on the card, nothing confirmed it.
	"unknown",
	"skipped",
}

// normalizePoR decodes a stored PoR with lowercase hex fields and the counter
// as 10 lowercase hex digits; nil if there is none.
func normalizePoR(raw json.RawMessage) *pipeline.PoR {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var aux struct {
		pipeline.PoR
		Counter json.RawMessage `json:"counter"`
	}
	if err := json.Unmarshal(raw, &aux); err != nil {
		return nil
	}
	por := aux.PoR
	por.Counter = ""
	var s string
	var n uint64
	switch {
	case json.Unmarshal(aux.Counter, &s) == nil:
		por.Counter = strings.ToLower(strings.ReplaceAll(s, " ", ""))
	case json.Unmarshal(aux.Counter, &n) == nil:
		por.Counter = fmt.Sprintf("%010x", n)
	}
	por.TAR = strings.ToLower(por.TAR)
	por.LastSW = strings.ToLower(por.LastSW)
	por.ResponseDataHex = strings.ToLower(por.ResponseDataHex)
	return &por
}

type campaignCardView struct {
	CardID          uuid.UUID     `json:"card_id"`
	ICCID           string        `json:"iccid"`
	IMSI            string        `json:"imsi"`
	MSISDN          string        `json:"msisdn"`
	Status          string        `json:"status"`
	Step            int           `json:"step"`
	TotalSteps      int           `json:"total_steps"`
	Attempts        int           `json:"attempts"`
	LastError       string        `json:"last_error"`
	UpdatedAt       time.Time     `json:"updated_at"`
	LastMTID        *uuid.UUID    `json:"last_mt_id"`
	PoR             *pipeline.PoR `json:"por"`
	ResponseDataHex string        `json:"response_data_hex"`
}

func newCampaignCardView(v store.CampaignCardView, sequences []int) campaignCardView {
	out := campaignCardView{
		CardID: v.CardID, ICCID: v.ICCID, IMSI: v.IMSI, MSISDN: v.MSISDN, Status: v.Status,
		TotalSteps: len(sequences), LastError: v.LastError, UpdatedAt: v.UpdatedAt.UTC(), LastMTID: v.LastMsgID,
		PoR: normalizePoR(v.PoR),
	}
	if i := slices.Index(sequences, v.CurrentStep); i >= 0 {
		out.Step = i + 1
	} else if len(sequences) > 0 && v.CurrentStep > sequences[len(sequences)-1] {
		out.Step = len(sequences)
	} else {
		out.Step = 1
	}
	if out.Status != "pending" && out.Status != "queued" && v.LastMsgID != nil {
		out.Attempts = v.RetryCount + 1
	}
	if out.PoR != nil {
		out.ResponseDataHex = out.PoR.ResponseDataHex
	}
	return out
}

// ---- handlers ----

func (a *API) listCampaigns(c *gin.Context) {
	p, err := paging(c)
	if err != nil {
		a.fail(c, err)
		return
	}
	ctx := c.Request.Context()
	q := a.db.WithContext(ctx).Model(&db.Campaign{})
	if status := c.Query("status"); status != "" {
		q = q.Where("status = ?", status)
	}
	if typ := c.Query("type"); typ != "" {
		q = q.Where("campaign_type = ?", typ)
	}
	if search := strings.TrimSpace(c.Query("search")); search != "" {
		q = q.Where("name ILIKE ?", "%"+escapeLike(search)+"%")
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		a.fail(c, err)
		return
	}
	var camps []db.Campaign
	if err := q.Order("created_at DESC").Offset(p.offset()).Limit(p.Size).Find(&camps).Error; err != nil {
		a.fail(c, err)
		return
	}
	ids := make([]uuid.UUID, len(camps))
	for i, camp := range camps {
		ids[i] = camp.ID
	}
	stats, err := a.query.CampaignStatsBatch(ctx, ids)
	if err != nil {
		a.fail(c, err)
		return
	}
	settings, err := loadSettings(ctx, a.db)
	if err != nil {
		a.fail(c, err)
		return
	}
	out := make([]campaignView, 0, len(camps))
	for _, camp := range camps {
		out = append(out, newCampaignView(camp, stats[camp.ID], settings))
	}
	listResponse(c, out, total, p)
}

func (a *API) getCampaign(c *gin.Context) {
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	v, err := a.campaignDetail(c.Request.Context(), id)
	if err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, v)
}

func (a *API) listCampaignCards(c *gin.Context) {
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	p, err := paging(c)
	if err != nil {
		a.fail(c, err)
		return
	}
	filter := store.CampaignCardFilter{CampaignID: id, Page: p.Page, PageSize: p.Size}
	if status := c.Query("status"); status != "" {
		if !slices.Contains(campaignCardStatuses, status) {
			a.fail(c, errBadRequest("status must be one of %s.", strings.Join(campaignCardStatuses, ", ")))
			return
		}
		filter.Status = status
	}
	ctx := c.Request.Context()
	var sequences []int
	var cards []store.CampaignCardView
	var total int64
	if err := withCardResults(ctx, a.db, id, func(tx *gorm.DB) error {
		err := tx.Model(&db.CampaignCommand{}).Where("campaign_id = ?", id).Order("sequence").Pluck("sequence", &sequences).Error
		if err == nil {
			cards, total, err = a.query.With(tx).ListCampaignCards(ctx, filter)
		}
		return err
	}); err != nil {
		a.fail(c, err)
		return
	}
	out := make([]campaignCardView, 0, len(cards))
	for _, card := range cards {
		out = append(out, newCampaignCardView(card, sequences))
	}
	listResponse(c, out, total, p)
}

// campaignAction runs a lifecycle transition and answers with the campaign.
func (a *API) campaignAction(fn func(context.Context, uuid.UUID) error) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, err := pathUUID(c, "id")
		if err != nil {
			a.fail(c, err)
			return
		}
		ctx := c.Request.Context()
		if err := fn(ctx, id); err != nil {
			a.fail(c, err)
			return
		}
		v, err := a.campaignDetail(ctx, id)
		if err != nil {
			a.fail(c, err)
			return
		}
		single(c, http.StatusOK, v)
	}
}

type createCampaignRequest struct {
	Name     string `json:"name"`
	Template *struct {
		ID     string         `json:"id"`
		Params map[string]any `json:"params"`
	} `json:"template"`
	ApplicationID *string `json:"application_id"`
	Commands      []struct {
		ApplicationID  string `json:"application_id"`
		ScriptHex      string `json:"script_hex"`
		ExpectResponse *bool  `json:"expect_response"`
	} `json:"commands"`
	CardIDs           []string `json:"card_ids"`
	CardGroupID       *string  `json:"card_group_id"`
	ProfileIDs        []string `json:"profile_ids"`
	MaxAttempts       *int     `json:"max_attempts"`
	ThrottleSMSPerSec *int     `json:"throttle_sms_per_sec"`
	createCampaignTiming
	// keyRotation is set by POST /key-rotations, keyCheck by POST
	// /cards/:id/check-keys, never from the JSON.
	keyRotation *keyrotation.Params
	keyCheck    bool
}

// createCampaignTiming: when a new campaign sends.
type createCampaignTiming struct {
	ScheduledAt *time.Time      `json:"scheduled_at"`
	SendWindow  json.RawMessage `json:"send_window"`
	Start       bool            `json:"start"`
}

func (a *API) loadApplicationByID(ctx context.Context, raw string) (db.Application, error) {
	var app db.Application
	id, err := uuid.Parse(raw)
	if err != nil {
		return app, errInvalid("application_id is not a valid ID.")
	}
	if err := a.db.WithContext(ctx).First(&app, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return app, errInvalid("No application with ID %s.", id)
		}
		return app, err
	}
	return app, nil
}

func parseIDs(field string, raw []string) ([]uuid.UUID, error) {
	out := make([]uuid.UUID, 0, len(raw))
	seen := map[uuid.UUID]bool{}
	for _, s := range raw {
		id, err := uuid.Parse(s)
		if err != nil {
			return nil, errBadRequest("%s: %q is not a valid ID.", field, s)
		}
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out, nil
}

func (a *API) createCampaign(c *gin.Context) {
	var req createCampaignRequest
	if err := bindJSON(c, &req); err != nil {
		a.fail(c, err)
		return
	}
	a.saveCampaign(c, req)
}

// saveCampaign creates the campaign of a request and its targets, and starts
// it when asked.
func (a *API) saveCampaign(c *gin.Context, req createCampaignRequest) {
	ctx := c.Request.Context()
	camp, cmds, apps, err := a.campaignFromRequest(ctx, req)
	if err != nil {
		a.fail(c, err)
		return
	}
	creator := currentPrincipal(c).actor()
	camp.CreatedBy = &creator

	cardIDs, err := parseIDs("card_ids", req.CardIDs)
	if err != nil {
		a.fail(c, err)
		return
	}
	profileIDs, err := parseIDs("profile_ids", req.ProfileIDs)
	if err != nil {
		a.fail(c, err)
		return
	}
	var groupID *uuid.UUID
	if req.CardGroupID != nil && *req.CardGroupID != "" {
		id, err := uuid.Parse(*req.CardGroupID)
		if err != nil {
			a.fail(c, errBadRequest("card_group_id is not a valid ID."))
			return
		}
		groupID = &id
	}

	var targets int64
	err = a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Omit("CAPFile", "Script", "CampaignCommands", "CampaignTargets").Create(&camp).Error; err != nil {
			return err
		}
		for i := range cmds {
			cmds[i].CampaignID = camp.ID
			if err := tx.Omit("Campaign", "Application").Create(&cmds[i]).Error; err != nil {
				return err
			}
		}
		var err error
		if targets, err = addTargets(ctx, tx, camp.ID, cardIDs, groupID, profileIDs, apps); err != nil {
			return err
		}
		if camp.CampaignType == "scp81" {
			return checkSCP81Targets(ctx, tx, camp.ID)
		}
		if req.keyRotation != nil {
			return a.prepareKeyRotation(ctx, tx, camp.ID, *req.keyRotation)
		}
		return nil
	})
	if err != nil {
		a.fail(c, err)
		return
	}

	// Until Postgres has counted it, it takes a large new campaign for a small
	// one, and a page of its card list for seconds of work.
	if targets >= largeCampaign {
		if err := a.db.WithContext(ctx).Exec("ANALYZE campaign_targets (campaign_id)").Error; err != nil {
			a.logger.Error("statistics of the campaigns' cards", zap.Error(err))
		}
	}

	if req.Start && camp.Status == "draft" {
		if err := a.campaign.StartCampaign(ctx, camp.ID); err != nil {
			var ae *apiError
			if errors.As(err, &ae) {
				err = newError(ae.Status, "The campaign was saved as a draft but did not start: %s", ae.Msg)
			}
			a.fail(c, err)
			return
		}
	}
	auditObject(c, "campaign", camp.ID.String(), camp.Name+": "+camp.Summary)
	v, err := a.campaignDetail(ctx, camp.ID)
	if err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusCreated, v)
}

// campaignFromRequest validates the request and builds the campaign, its
// commands and their applications (not yet saved).
func (a *API) campaignFromRequest(ctx context.Context, req createCampaignRequest) (db.Campaign, []db.CampaignCommand, []db.Application, error) {
	camp := db.Campaign{ID: uuid.New(), Name: strings.TrimSpace(req.Name), Status: "draft", MaxAttempts: 1}
	if camp.Name == "" {
		return camp, nil, nil, errInvalid("Give the campaign a name.")
	}
	if req.MaxAttempts != nil {
		if *req.MaxAttempts < 1 || *req.MaxAttempts > 10 {
			return camp, nil, nil, errInvalid("max_attempts must be 1–10.")
		}
		camp.MaxAttempts = *req.MaxAttempts
	}
	if req.ThrottleSMSPerSec != nil {
		if *req.ThrottleSMSPerSec < 1 || *req.ThrottleSMSPerSec > 10000 {
			return camp, nil, nil, errInvalid("throttle_sms_per_sec must be 1–10000.")
		}
		camp.ThrottleSMSPerSec = req.ThrottleSMSPerSec
	}
	win, err := pipeline.ParseSendWindow(req.SendWindow)
	if err != nil {
		return camp, nil, nil, errInvalid("%s", err.Error())
	}
	if win != nil {
		camp.SendWindow = win.JSON()
	}
	if req.ScheduledAt != nil && req.ScheduledAt.After(time.Now()) {
		at := req.ScheduledAt.UTC()
		camp.ScheduledAt = &at
		camp.Status = "scheduled"
	}

	var cmds []db.CampaignCommand
	var apps []db.Application
	switch {
	case req.keyRotation != nil:
		cmds, app, err := a.keyRotationCampaign(ctx, &camp, req)
		if err != nil {
			return camp, nil, nil, err
		}
		return camp, cmds, []db.Application{app}, nil
	case req.keyCheck:
		cmds, app, err := a.keyCheckCampaign(ctx, &camp, req)
		if err != nil {
			return camp, nil, nil, err
		}
		return camp, cmds, []db.Application{app}, nil
	case req.Template != nil && req.Template.ID == keyrotation.CampaignType:
		return camp, nil, nil, errInvalid("Key rotations are created with POST /api/v1/key-rotations, by a key custodian or an admin.")
	case req.Template != nil && req.Template.ID == keyrotation.CheckType:
		return camp, nil, nil, errInvalid("Key checks are started with POST /api/v1/cards/{id}/check-keys, by a key custodian or an admin.")
	case req.Template != nil && len(req.Commands) > 0:
		return camp, nil, nil, errInvalid("Send either template (with application_id) or commands, not both.")
	case req.Template != nil:
		if req.ApplicationID == nil || *req.ApplicationID == "" {
			return camp, nil, nil, errInvalid("application_id is required with a template.")
		}
		app, err := a.loadApplicationByID(ctx, *req.ApplicationID)
		if err != nil {
			return camp, nil, nil, err
		}
		params := req.Template.Params
		if params == nil {
			params = map[string]any{}
		}
		if strings.HasPrefix(req.Template.ID, "scp81_") {
			cmds, err := a.scp81Campaign(&camp, app, req.Template.ID, params)
			if err != nil {
				return camp, nil, nil, err
			}
			return camp, cmds, []db.Application{app}, nil
		}
		build, err := rfm.BuildScript(req.Template.ID, params)
		if err != nil {
			return camp, nil, nil, buildError(err, http.StatusUnprocessableEntity)
		}
		raw, err := json.Marshal(params)
		if err != nil {
			return camp, nil, nil, err
		}
		tid := build.TemplateID
		camp.CampaignType, camp.TemplateID, camp.TemplateParams, camp.Summary = "rfm", &tid, raw, build.Summary
		cmds = []db.CampaignCommand{{ID: uuid.New(), Sequence: 1, ApplicationID: app.ID, Script: build.Script, ExpectResponse: true}}
		apps = []db.Application{app}
	case len(req.Commands) > 0:
		for i, in := range req.Commands {
			app, err := a.loadApplicationByID(ctx, in.ApplicationID)
			if err != nil {
				return camp, nil, nil, newError(http.StatusUnprocessableEntity, "Command %d: %s", i+1, err.Error())
			}
			script, err := parseHex(in.ScriptHex)
			if err != nil || len(script) == 0 {
				return camp, nil, nil, errInvalid("Command %d: script_hex must be hex.", i+1)
			}
			expect := true
			if in.ExpectResponse != nil {
				expect = *in.ExpectResponse
			}
			cmds = append(cmds, db.CampaignCommand{ID: uuid.New(), Sequence: i + 1, ApplicationID: app.ID, Script: script, ExpectResponse: expect})
			apps = append(apps, app)
		}
		camp.CampaignType = "script"
		camp.Summary = fmt.Sprintf("%d command", len(cmds))
		if len(cmds) != 1 {
			camp.Summary += "s"
		}
	default:
		return camp, nil, nil, errInvalid("Send a template with application_id, or commands.")
	}
	return camp, cmds, apps, nil
}

// largeCampaign is a number of cards from which on the statistics of Postgres
// cannot wait for its next round.
const largeCampaign = 50_000

// addTargets inserts the union of the card IDs, the group's members and the
// profiles' active cards, and checks that every card's profile has the
// campaign's applications; it returns their number. In the order of the indexes, millions of cards go in
// faster.
func addTargets(ctx context.Context, tx *gorm.DB, campaignID uuid.UUID, cardIDs []uuid.UUID, groupID *uuid.UUID, profileIDs []uuid.UUID, apps []db.Application) (int64, error) {
	tx = tx.WithContext(ctx)
	if len(cardIDs) > 0 {
		res := tx.Exec(`INSERT INTO campaign_targets (campaign_id, card_id)
			SELECT ?, id FROM cards WHERE id IN ? ON CONFLICT DO NOTHING`, campaignID, cardIDs)
		if res.Error != nil {
			return 0, res.Error
		}
		if int(res.RowsAffected) != len(cardIDs) {
			var missing []string
			if err := tx.Raw(`SELECT x::text FROM unnest(?::uuid[]) AS x WHERE x NOT IN (SELECT id FROM cards)`, uuidArray(cardIDs)).
				Scan(&missing).Error; err != nil {
				return 0, err
			}
			return 0, errInvalid("Unknown card ID(s): %s.", strings.Join(missing, ", "))
		}
	}
	if groupID != nil {
		var groups []db.CardGroup
		if err := tx.Select("id", "rule").Where("id = ?", *groupID).Find(&groups).Error; err != nil {
			return 0, err
		}
		if len(groups) == 0 {
			return 0, errInvalid("No card group with ID %s.", *groupID)
		}
		var rule *groupRule
		if len(groups[0].Rule) > 0 {
			rule = &groupRule{}
			if err := json.Unmarshal(groups[0].Rule, rule); err != nil {
				return 0, err
			}
		}
		// A rule group's cards are the ones that match now.
		where, args := groupMembersWhere(*groupID, rule)
		if err := tx.Exec(`INSERT INTO campaign_targets (campaign_id, card_id)
			SELECT ?, c.id FROM cards c WHERE `+where+` ORDER BY c.id ON CONFLICT DO NOTHING`, append([]any{campaignID}, args...)...).Error; err != nil {
			return 0, err
		}
	}
	if len(profileIDs) > 0 {
		var n int64
		if err := tx.Model(&db.Profile{}).Where("id IN ?", profileIDs).Count(&n).Error; err != nil {
			return 0, err
		}
		if int(n) != len(profileIDs) {
			return 0, errInvalid("profile_ids contains an unknown profile.")
		}
		if err := tx.Exec(`INSERT INTO campaign_targets (campaign_id, card_id)
			SELECT ?, id FROM cards WHERE profile_id IN ? AND status = 'active' ORDER BY id ON CONFLICT DO NOTHING`, campaignID, profileIDs).Error; err != nil {
			return 0, err
		}
	}
	var total int64
	if err := tx.Model(&db.CampaignTarget{}).Where("campaign_id = ?", campaignID).Count(&total).Error; err != nil {
		return 0, err
	}
	if total == 0 {
		return 0, errInvalid("The campaign has no target cards. Choose cards, a card group or profiles with cards.")
	}
	for _, app := range apps {
		var bad []struct {
			ICCID       string `gorm:"column:iccid"`
			ProfileName string `gorm:"column:profile_name"`
		}
		if err := tx.Raw(`
			SELECT c.iccid, p.name AS profile_name
			FROM campaign_targets t JOIN cards c ON c.id = t.card_id JOIN profiles p ON p.id = c.profile_id
			WHERE t.campaign_id = ? AND c.profile_id <> ?
			ORDER BY c.iccid LIMIT 1`, campaignID, app.ProfileID).Scan(&bad).Error; err != nil {
			return 0, err
		}
		if len(bad) > 0 {
			return 0, errInvalid("Card %s (profile %q) does not have the application %q (TAR %s).",
				bad[0].ICCID, bad[0].ProfileName, app.Name, lowerHex(app.TAR))
		}
	}
	return total, nil
}

// uuidArray renders IDs as a Postgres array literal.
func uuidArray(ids []uuid.UUID) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = id.String()
	}
	return "{" + strings.Join(parts, ",") + "}"
}
