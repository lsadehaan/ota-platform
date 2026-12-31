package controlplane

import (
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"ota-platform/internal/cardgroup"
	"ota-platform/internal/pipeline"
	"ota-platform/internal/store"
)

type messageView struct {
	ID               uuid.UUID     `json:"id"`
	CampaignID       *uuid.UUID    `json:"campaign_id"`
	CardID           uuid.UUID     `json:"card_id"`
	MSISDN           string        `json:"msisdn"`
	Direction        string        `json:"direction"`
	Status           string        `json:"status"`
	CreatedAt        time.Time     `json:"created_at"`
	UpdatedAt        time.Time     `json:"updated_at"`
	Counter          *string       `json:"counter"`
	SMPPMessageID    *string       `json:"smpp_message_id"`
	DLRStatus        *string       `json:"dlr_status"`
	ScriptHex        string        `json:"script_hex"`
	PayloadHex       string        `json:"payload_hex"`
	SecuredHex       string        `json:"secured_hex"`
	MTID             *uuid.UUID    `json:"mt_id"`
	MOID             *uuid.UUID    `json:"mo_id"`
	DeliverReportHex string        `json:"deliver_report_hex"`
	ServingNode      string        `json:"serving_node"`
	Error            string        `json:"error"`
	PoR              *pipeline.PoR `json:"por"`
}

func newMessageView(m store.MessageRecord) messageView {
	v := messageView{
		ID: m.ID, CampaignID: m.CampaignID, CardID: m.CardID, MSISDN: m.MSISDN, Direction: m.Direction,
		Status: m.Status, CreatedAt: m.CreatedAt.UTC(), UpdatedAt: m.UpdatedAt.UTC(),
		SMPPMessageID: m.SMPPMessageID, DLRStatus: m.DLRStatus,
		SecuredHex: lowerHex(m.SecuredPayload), MTID: m.MTID, MOID: m.MOID,
		DeliverReportHex: lowerHex(m.DeliverReport), PoR: normalizePoR(m.PoR),
	}
	if m.Direction == "MO" {
		v.PayloadHex = lowerHex(m.RawPayload)
	} else {
		v.ScriptHex = lowerHex(m.RawPayload)
	}
	if m.CounterHex != nil && *m.CounterHex != "" {
		ctr := strings.ToLower(*m.CounterHex)
		v.Counter = &ctr
	}
	if m.ErrorCode != nil {
		v.Error = *m.ErrorCode
	}
	if m.ServingNode != nil {
		v.ServingNode = *m.ServingNode
	}
	return v
}

func (a *API) respondMessages(c *gin.Context, filter store.MessageFilter, p pageParams) {
	filter.Page, filter.PageSize = p.Page, p.Size
	msgs, total, err := a.query.ListMessages(c.Request.Context(), filter)
	if err != nil {
		a.fail(c, err)
		return
	}
	out := make([]messageView, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, newMessageView(m))
	}
	listResponse(c, out, total, p)
}

func queryTime(c *gin.Context, name string) (time.Time, error) {
	v := c.Query(name)
	if v == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return t, errBadRequest("%s must be an RFC 3339 time.", name)
	}
	return t.UTC(), nil
}

func (a *API) listMessages(c *gin.Context) {
	p, err := paging(c)
	if err != nil {
		a.fail(c, err)
		return
	}
	var f store.MessageFilter
	if f.CampaignID, err = queryUUID(c, "campaign_id"); err != nil {
		a.fail(c, err)
		return
	}
	if f.CardID, err = queryUUID(c, "card_id"); err != nil {
		a.fail(c, err)
		return
	}
	f.MSISDN = strings.TrimPrefix(strings.TrimSpace(c.Query("msisdn")), "+")
	if d := strings.ToUpper(strings.TrimSpace(c.Query("direction"))); d != "" {
		if d != "MT" && d != "MO" {
			a.fail(c, errBadRequest("direction must be MT or MO."))
			return
		}
		f.Direction = d
	}
	f.Status = strings.TrimSpace(c.Query("status"))
	if f.From, err = queryTime(c, "from"); err != nil {
		a.fail(c, err)
		return
	}
	if f.To, err = queryTime(c, "to"); err != nil {
		a.fail(c, err)
		return
	}
	a.respondMessages(c, f, p)
}

func (a *API) getMessage(c *gin.Context) {
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	m, err := a.query.GetMessage(c.Request.Context(), id)
	if err != nil {
		a.fail(c, err)
		return
	}
	if m == nil {
		a.fail(c, errNotFound("No message with this ID."))
		return
	}
	single(c, http.StatusOK, newMessageView(*m))
}

// getSystemHealth always answers 200; status "degraded" says a component is down.
func (a *API) getSystemHealth(c *gin.Context) {
	type component struct {
		Name      string  `json:"name"`
		Status    string  `json:"status"`
		Details   string  `json:"details,omitempty"`
		LatencyMs float64 `json:"latency_ms"`
	}
	dbc := component{Name: "database", Status: "up"}
	start := time.Now()
	sqlDB, err := a.db.DB()
	if err == nil {
		err = sqlDB.PingContext(c.Request.Context())
	}
	dbc.LatencyMs = float64(time.Since(start).Microseconds()) / 1000
	if err != nil {
		dbc.Status, dbc.Details = "down", err.Error()
	}
	components := []component{dbc}
	for _, e := range a.engineViews() {
		// Without a link the engine leaves its cards to the others.
		comp := component{Name: "engine " + e.Name, Status: "up", Details: fmt.Sprintf("%d of %d card groups", e.CardGroups, cardgroup.Count)}
		if !e.CanSend {
			comp.Status, comp.Details = "down", comp.Details+", no link to the SMSC"
		}
		components = append(components, comp)
	}
	if a.channelStats != nil {
		depths := a.state(c.Request.Context()).ChannelDepths
		parts := make([]string, 0, len(depths))
		for name, n := range depths {
			parts = append(parts, name+"="+strconv.Itoa(n))
		}
		sort.Strings(parts)
		components = append(components, component{Name: "pipeline", Status: "up", Details: strings.Join(parts, " ")})
	}
	status := "healthy"
	for _, comp := range components {
		if comp.Status != "up" {
			status = "degraded"
		}
	}
	single(c, http.StatusOK, gin.H{"status": status, "timestamp": time.Now().UTC(), "components": components})
}

func (a *API) getErrorSummary(c *gin.Context) {
	campaignID, err := queryUUID(c, "campaign_id")
	if err != nil {
		a.fail(c, err)
		return
	}
	summary, err := a.query.ErrorSummary(c.Request.Context(), time.Now().UTC().Add(-24*time.Hour), campaignID)
	if err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, summary)
}
