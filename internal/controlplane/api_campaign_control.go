package controlplane

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"ota-platform/internal/db"
	"ota-platform/internal/pipeline"
)

// Campaign settings that change after creation: the throttle (also while the
// campaign runs) and the scheduled start. Plus the per-card result export.

var (
	throttleStatuses = []string{"draft", "scheduled", "running", "paused"}
	scheduleStatuses = []string{"draft", "scheduled"}
)

const maxThrottle = 10000

// setCampaignThrottle: PUT /campaigns/:id/throttle {throttle_sms_per_sec: n | null}.
// A running campaign takes the new rate within 2 seconds; cards already
// waiting for a slot keep theirs.
func (a *API) setCampaignThrottle(c *gin.Context) {
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	var req struct {
		ThrottleSMSPerSec *int `json:"throttle_sms_per_sec"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		a.fail(c, errBadRequest("The body must be JSON with throttle_sms_per_sec (a number, or null for no throttle)."))
		return
	}
	if t := req.ThrottleSMSPerSec; t != nil && (*t < 1 || *t > maxThrottle) {
		a.fail(c, errInvalid("throttle_sms_per_sec must be 1–%d, or null for no throttle.", maxThrottle))
		return
	}
	ctx := c.Request.Context()
	var before *int
	err = a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		camp, err := lockCampaign(ctx, tx, id)
		if err != nil {
			return err
		}
		if !slices.Contains(throttleStatuses, camp.Status) {
			return errConflict("The campaign is %s; the throttle changes only before or while it runs.", camp.Status)
		}
		before = camp.ThrottleSMSPerSec
		return setStatus(ctx, tx, id, map[string]any{"throttle_sms_per_sec": req.ThrottleSMSPerSec})
	})
	if err != nil {
		a.fail(c, err)
		return
	}
	if a.throttle != nil {
		perSec := 0
		if req.ThrottleSMSPerSec != nil {
			perSec = *req.ThrottleSMSPerSec
		}
		a.throttle.Set(id.String(), perSec)
	}
	auditObject(c, "campaign", id.String(), "Throttle "+throttleText(before)+" → "+throttleText(req.ThrottleSMSPerSec))
	v, err := a.campaignDetail(ctx, id)
	if err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, v)
}

func throttleText(t *int) string {
	if t == nil {
		return "none"
	}
	return strconv.Itoa(*t) + " SMS/s"
}

// setCampaignSchedule: PUT /campaigns/:id/schedule {scheduled_at: time | null}.
// A time in the future schedules a draft or moves a scheduled start; null
// cancels the schedule (the campaign goes back to draft).
func (a *API) setCampaignSchedule(c *gin.Context) {
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	var req struct {
		ScheduledAt *time.Time `json:"scheduled_at"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		a.fail(c, errBadRequest("The body must be JSON with scheduled_at (an RFC 3339 time, or null to cancel)."))
		return
	}
	if req.ScheduledAt != nil && !req.ScheduledAt.After(time.Now()) {
		a.fail(c, errInvalid("scheduled_at must be in the future. To start now, use start."))
		return
	}
	ctx := c.Request.Context()
	err = a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		camp, err := lockCampaign(ctx, tx, id)
		if err != nil {
			return err
		}
		if !slices.Contains(scheduleStatuses, camp.Status) {
			return errConflict("The campaign is %s; only a draft or scheduled campaign has a start time to set.", camp.Status)
		}
		if req.ScheduledAt == nil {
			return setStatus(ctx, tx, id, map[string]any{"status": "draft", "scheduled_at": nil})
		}
		return setStatus(ctx, tx, id, map[string]any{"status": "scheduled", "scheduled_at": req.ScheduledAt.UTC()})
	})
	if err != nil {
		a.fail(c, err)
		return
	}
	if req.ScheduledAt == nil {
		auditObject(c, "campaign", id.String(), "Schedule cancelled")
	} else {
		auditObject(c, "campaign", id.String(), "Start at "+req.ScheduledAt.UTC().Format(time.RFC3339))
	}
	v, err := a.campaignDetail(ctx, id)
	if err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, v)
}

// resultRow is one card's latest state in a campaign, for the export.
type resultRow struct {
	ICCID       string
	IMSI        string
	MSISDN      string
	Status      string
	CurrentStep int
	RetryCount  int
	LastError   string
	UpdatedAt   time.Time
	LastMsgID   *uuid.UUID
	PoR         []byte
}

// exportCampaignResults: GET /campaigns/:id/results.csv, one row per target
// card with its outcome and PoR, by ICCID. No keys.
func (a *API) exportCampaignResults(c *gin.Context) {
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	if err := withCardResults(c.Request.Context(), a.db, id, func(tx *gorm.DB) error { return a.writeCampaignResults(c, tx, id) }); err != nil {
		if c.Writer.Written() {
			a.logger.Error("export campaign results", zap.String("campaign_id", id.String()), zap.Error(err))
			// Close the connection, so that the client does not take a part for the whole.
			if conn, _, err := http.NewResponseController(c.Writer).Hijack(); err == nil {
				_ = conn.Close()
			}
			return
		}
		a.fail(c, err)
	}
}

func (a *API) writeCampaignResults(c *gin.Context, tx *gorm.DB, id uuid.UUID) error {
	ctx := c.Request.Context()
	query := a.query.With(tx)
	var camp db.Campaign
	// The results of millions of cards take a slow client longer than the
	// server's WriteTimeout. The transaction is idle while the client reads.
	if err := http.NewResponseController(c.Writer).SetWriteDeadline(time.Now().Add(30 * time.Minute)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return err
	}
	if err := tx.Exec("SET LOCAL idle_in_transaction_session_timeout = '31min'").Error; err != nil {
		return err
	}
	if err := tx.Select("id", "name").First(&camp, "id = ?", id).Error; err != nil {
		return err
	}
	var steps int64
	if err := tx.Model(&db.CampaignCommand{}).Where("campaign_id = ?", id).Count(&steps).Error; err != nil {
		return err
	}
	since, err := query.CampaignSince(ctx, id)
	if err != nil {
		return err
	}

	// One query for all cards, read in parts. DECLARE takes no parameters.
	if err := tx.Exec("SET LOCAL cursor_tuple_fraction = 1").Error; err != nil {
		return err
	}
	if err := tx.Exec(fmt.Sprintf(`
		DECLARE results NO SCROLL CURSOR FOR
		SELECT c.iccid, c.imsi, c.msisdn, l.status, l.current_step, l.retry_count,
		       l.last_error, l.updated_at, l.last_msg_id, l.por
		FROM campaign_cards('%s', '%s') l
		JOIN cards c ON c.id = l.card_id
		ORDER BY c.iccid`, id, since.UTC().Format(time.RFC3339Nano))).Error; err != nil {
		return err
	}

	c.Header("Content-Type", "text/csv; charset=utf-8")
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", "campaign-"+fileSafe(camp.Name)+"-results.csv"))
	w := csv.NewWriter(c.Writer)
	defer w.Flush()
	_ = w.Write([]string{"iccid", "imsi", "msisdn", "result", "step", "steps", "attempts", "por_status", "por_ok",
		"last_sw", "response_data_hex", "por_transport", "error", "updated_at"})

	rows := 0
	for {
		var batch []resultRow
		if err := tx.Raw("FETCH 2000 FROM results").Scan(&batch).Error; err != nil {
			return err
		}
		var msgs []uuid.UUID
		for _, r := range batch {
			if len(r.PoR) == 0 && r.LastMsgID != nil {
				msgs = append(msgs, *r.LastMsgID)
			}
		}
		pors, err := query.MessagePoRs(ctx, msgs)
		if err != nil {
			return err
		}
		for _, r := range batch {
			if len(r.PoR) == 0 && r.LastMsgID != nil {
				r.PoR = pors[*r.LastMsgID]
			}
			var por pipeline.PoR
			porStatus, porOK := "", ""
			if len(r.PoR) > 0 && !bytes.Equal(r.PoR, []byte("null")) && json.Unmarshal(r.PoR, &por) == nil {
				porStatus = fmt.Sprintf("%02x %s", por.StatusCode, por.StatusText)
				porOK = strconv.FormatBool(por.OK)
			}
			if err := w.Write([]string{r.ICCID, r.IMSI, r.MSISDN, r.Status, strconv.Itoa(r.CurrentStep),
				strconv.FormatInt(steps, 10), strconv.Itoa(r.RetryCount + 1), porStatus, porOK, por.LastSW,
				por.ResponseDataHex, por.Transport, csvSafe(r.LastError), r.UpdatedAt.UTC().Format(time.RFC3339)}); err != nil {
				return err
			}
		}
		rows += len(batch)
		if len(batch) < 2000 {
			break
		}
	}
	auditObject(c, "campaign", id.String(), fmt.Sprintf("Results of %s: %d cards", camp.Name, rows))
	return nil
}

// fileSafe keeps letters, digits, dot, dash and underscore for a file name.
func fileSafe(s string) string {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			out = append(out, r)
		case r == ' ':
			out = append(out, '-')
		}
	}
	if len(out) == 0 {
		return "campaign"
	}
	if len(out) > 60 {
		out = out[:60]
	}
	return string(out)
}
