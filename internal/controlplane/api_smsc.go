package controlplane

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"ota-platform/internal/pipeline"
)

// SMSCLinkInfo is the SMPP bind as configured (no password).
type SMSCLinkInfo struct {
	Host        string `json:"host"`
	Port        int    `json:"port"`
	SystemID    string `json:"system_id"`
	SourceAddr  string `json:"source_addr"`
	Connections int    `json:"connections"`
	WindowSize  int    `json:"window_size"`
	TLS         bool   `json:"tls"`
}

// SMSCLink is the engine's SMPP link to the SMSC.
type SMSCLink interface {
	Info() SMSCLinkInfo
	ActiveConnections() int
	WindowInUse() int64
	WindowCapacity() int64
}

// SetSMSCLink gives the API the link and the gate that switches sending.
// queueDepth counts SMS waiting at the engine (throttle and transport).
func (a *API) SetSMSCLink(link SMSCLink, gate *pipeline.LinkGate, queueDepth func() int64) {
	a.smsc, a.linkGate, a.queueDepth = link, gate, queueDepth
}

type smscLinkRow struct {
	Sending   bool
	Reason    string
	ChangedBy *string
	ChangedAt *time.Time
	RateCap   *int `gorm:"column:rate_cap_sms_per_sec"`
}

func (smscLinkRow) TableName() string { return "smsc_link" }

type smscLinkView struct {
	SMSCLinkInfo
	State             string     `json:"state"` // bound, partly_bound, not_bound
	ActiveConnections int        `json:"active_connections"`
	WindowInUse       int64      `json:"window_in_use"`
	WindowCapacity    int64      `json:"window_capacity"`
	QueueDepth        int64      `json:"queue_depth"`
	LimitedBy         string     `json:"limited_by"` // while SMS wait: window, rate or ""
	Sending           bool       `json:"sending"`
	Reason            string     `json:"reason"`
	RateCapSMSPerSec  *int       `json:"rate_cap_sms_per_sec"`
	ChangedBy         *string    `json:"changed_by"`
	ChangedAt         *time.Time `json:"changed_at"`
}

func (a *API) smscLinkView(ctx context.Context) (smscLinkView, error) {
	var row smscLinkRow
	if err := a.db.WithContext(ctx).Take(&row).Error; err != nil {
		return smscLinkView{}, err
	}
	v := smscLinkView{Sending: row.Sending, Reason: row.Reason, ChangedBy: row.ChangedBy, ChangedAt: utcPtr(row.ChangedAt),
		RateCapSMSPerSec: row.RateCap, State: "not_bound"}
	if a.smsc != nil {
		v.SMSCLinkInfo = a.smsc.Info()
		v.ActiveConnections = a.smsc.ActiveConnections()
		v.WindowInUse = a.smsc.WindowInUse()
		v.WindowCapacity = a.smsc.WindowCapacity()
		switch {
		case v.ActiveConnections >= v.Connections && v.Connections > 0:
			v.State = "bound"
		case v.ActiveConnections > 0:
			v.State = "partly_bound"
		}
	}
	if a.queueDepth != nil {
		v.QueueDepth = a.queueDepth()
	}
	switch {
	case v.ActiveConnections > 0 && v.WindowInUse >= int64(v.ActiveConnections*v.WindowSize) &&
		(v.QueueDepth > 0 || v.ActiveConnections < v.Connections):
		// There is a sender for every place of all connections: with one of them
		// down, senders wait although the queue in front of them is empty.
		v.LimitedBy = "window"
	case v.QueueDepth > 0 && a.throttle != nil && a.throttle.Queued() > 0:
		v.LimitedBy = "rate"
	}
	return v, nil
}

// getSMSCLink: GET /smsc/link.
func (a *API) getSMSCLink(c *gin.Context) {
	v, err := a.smscLinkView(c.Request.Context())
	if err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, v)
}

// setSMSCLink: PUT /smsc/link {sending, reason}. Off holds new SMS of every
// campaign; the bind stays up for receipts and answers of SMS already sent.
func (a *API) setSMSCLink(c *gin.Context) {
	var req struct {
		Sending *bool  `json:"sending"`
		Reason  string `json:"reason"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.Sending == nil {
		a.fail(c, errBadRequest("The body must be JSON with sending (true or false) and an optional reason."))
		return
	}
	reason := strings.TrimSpace(req.Reason)
	if len(reason) > 200 {
		a.fail(c, errInvalid("reason is at most 200 characters."))
		return
	}
	ctx := c.Request.Context()
	actor := currentPrincipal(c).actor()
	if err := a.db.WithContext(ctx).Model(&smscLinkRow{}).Where("id = 1").Updates(map[string]any{
		"sending": *req.Sending, "reason": reason, "changed_by": actor, "changed_at": time.Now(),
	}).Error; err != nil {
		a.fail(c, err)
		return
	}
	a.linkGate.Set(!*req.Sending)
	summary := "Sending switched off"
	if *req.Sending {
		summary = "Sending switched on"
	}
	if reason != "" {
		summary += ": " + reason
	}
	auditObject(c, "smsc_link", "smsc", summary)
	v, err := a.smscLinkView(ctx)
	if err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, v)
}

// maxRateCap is the highest rate cap of the link, in SMS per second.
const maxRateCap = 100000

// setSMSCRateCap: PUT /smsc/rate-cap {rate_cap_sms_per_sec: n | null} (admin).
// The cap paces the SMS of all campaigns together on the link, on top of each
// campaign's own throttle; null removes it. It applies within 2 seconds on
// every engine, at once on this one.
func (a *API) setSMSCRateCap(c *gin.Context) {
	var req struct {
		RateCap *int `json:"rate_cap_sms_per_sec"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		a.fail(c, errBadRequest("The body must be JSON with rate_cap_sms_per_sec (a number, or null for no cap)."))
		return
	}
	if r := req.RateCap; r != nil && (*r < 1 || *r > maxRateCap) {
		a.fail(c, errInvalid("rate_cap_sms_per_sec must be 1–%d, or null for no cap.", maxRateCap))
		return
	}
	ctx := c.Request.Context()
	var before smscLinkRow
	if err := a.db.WithContext(ctx).Take(&before).Error; err != nil {
		a.fail(c, err)
		return
	}
	if err := a.db.WithContext(ctx).Model(&smscLinkRow{}).Where("id = 1").
		Update("rate_cap_sms_per_sec", req.RateCap).Error; err != nil {
		a.fail(c, err)
		return
	}
	if a.throttle != nil {
		a.throttle.SetCap(capValue(req.RateCap))
	}
	auditObject(c, "smsc_link", "smsc", "Rate cap "+throttleText(before.RateCap)+" → "+throttleText(req.RateCap))
	v, err := a.smscLinkView(ctx)
	if err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, v)
}

func capValue(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

// WatchSMSCLink keeps gate and the throttle's link cap in step with the
// stored switch and cap (set by this or another engine), every 2 s until ctx
// ends.
func WatchSMSCLink(ctx context.Context, database *gorm.DB, gate *pipeline.LinkGate, throttle *pipeline.Throttle, logger *zap.Logger) {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		var row smscLinkRow
		if err := database.WithContext(ctx).Take(&row).Error; err != nil {
			if ctx.Err() == nil {
				logger.Warn("read the SMSC link switch", zap.Error(err))
			}
		} else {
			if gate.Off() == row.Sending {
				logger.Info("SMSC link sending", zap.Bool("on", row.Sending))
			}
			gate.Set(!row.Sending)
			if c := capValue(row.RateCap); c != throttle.Cap() {
				logger.Info("SMSC link rate cap", zap.Int("sms_per_sec", c))
				throttle.SetCap(c)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
