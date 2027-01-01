package controlplane

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// The audit trail: who did what, when, with what result. Every request that
// changes something is recorded after it is answered, also when it was
// refused (outcome denied) or failed; so are exports, sign-ins and what the
// engine does by itself (a scheduled start). Request bodies are never
// recorded, so no key value, password or API key reaches the trail; handlers
// add a summary and details made of names and counts only. audit_events is
// append-only in the database.

// auditActions names the recorded routes. Routes not listed here and not
// GET are recorded under "METHOD path".
var auditActions = map[string]auditAction{
	"POST /api/v1/keys":          {"api_key.create", "api_key"},
	"DELETE /api/v1/keys/:id":    {"api_key.revoke", "api_key"},
	"POST /api/v1/users":         {"user.create", "user"},
	"PUT /api/v1/users/:id":      {"user.update", "user"},
	"POST /api/v1/me/password":   {"user.password_change", "user"},
	"POST /api/v1/auth/sign-out": {"auth.sign_out", "user"},
	"POST /api/v1/auth/setup":    {"auth.setup", "user"},

	"POST /api/v1/profiles":                           {"profile.create", "profile"},
	"PUT /api/v1/profiles/:id":                        {"profile.update", "profile"},
	"DELETE /api/v1/profiles/:id":                     {"profile.delete", "profile"},
	"POST /api/v1/profiles/:id/applications":          {"application.create", "profile"},
	"PUT /api/v1/profiles/:id/applications/:appId":    {"application.update", "profile"},
	"DELETE /api/v1/profiles/:id/applications/:appId": {"application.delete", "profile"},

	"POST /api/v1/cards":                            {"card.create", "card"},
	"POST /api/v1/cards/import":                     {"card.import", "card"},
	"GET /api/v1/cards/export":                      {"card.export", "card"},
	"PUT /api/v1/cards/:id":                         {"card.update", "card"},
	"DELETE /api/v1/cards/:id":                      {"card.delete", "card"},
	"PUT /api/v1/cards/:id/scp81":                   {"card.scp81_keys", "card"},
	"POST /api/v1/cards/:id/scp81/check-psk":        {"card.check_psk", "card"},
	"POST /api/v1/cards/:id/check-keys":             {"card.check_keys", "card"},
	"PUT /api/v1/cards/:id/counters/:appId":         {"card.counter_resync", "card"},
	"PUT /api/v1/card-groups/:id/scp81-endpoint":    {"card_group.scp81_endpoint", "card_group"},
	"DELETE /api/v1/card-groups/:id/scp81-endpoint": {"card_group.scp81_endpoint_delete", "card_group"},
	"POST /api/v1/key-imports":                      {"key.import", "key_import"},
	"POST /api/v1/key-imports/file":                 {"key.import", "key_import"},

	"POST /api/v1/derivation-methods":                                {"derivation_method.create", "derivation_method"},
	"POST /api/v1/derivation-methods/dry-run":                        {"derivation_method.dry_run", "derivation_method"},
	"DELETE /api/v1/derivation-methods/:id":                          {"derivation_method.delete", "derivation_method"},
	"POST /api/v1/derivation-methods/:id/versions":                   {"derivation_method.add_version", "derivation_method"},
	"POST /api/v1/derivation-methods/:id/versions/:version/activate": {"derivation_method.activate", "derivation_method"},
	"POST /api/v1/master-keys":                                       {"master_key.create", "master_key"},
	"DELETE /api/v1/master-keys/:label":                              {"master_key.delete", "master_key"},

	"POST /api/v1/card-groups":               {"card_group.create", "card_group"},
	"PUT /api/v1/card-groups/:id":            {"card_group.update", "card_group"},
	"DELETE /api/v1/card-groups/:id":         {"card_group.delete", "card_group"},
	"POST /api/v1/card-groups/:id/members":   {"card_group.add_members", "card_group"},
	"DELETE /api/v1/card-groups/:id/members": {"card_group.remove_members", "card_group"},

	"POST /api/v1/templates/:id/build": {"template.build", "template"},

	"POST /api/v1/campaigns":                  {"campaign.create", "campaign"},
	"POST /api/v1/campaigns/:id/start":        {"campaign.start", "campaign"},
	"POST /api/v1/campaigns/:id/pause":        {"campaign.pause", "campaign"},
	"POST /api/v1/campaigns/:id/resume":       {"campaign.resume", "campaign"},
	"POST /api/v1/campaigns/:id/abort":        {"campaign.abort", "campaign"},
	"POST /api/v1/campaigns/:id/retry-failed": {"campaign.retry_failed", "campaign"},
	"PUT /api/v1/campaigns/:id/throttle":      {"campaign.throttle", "campaign"},
	"PUT /api/v1/campaigns/:id/schedule":      {"campaign.schedule", "campaign"},
	"PUT /api/v1/campaigns/:id/send-window":   {"campaign.send_window", "campaign"},
	"POST /api/v1/campaigns/:id/approve":      {"campaign.approve", "campaign"},
	"POST /api/v1/key-rotations":              {"key_rotation.create", "campaign"},
	"GET /api/v1/campaigns/:id/results.csv":   {"campaign.export", "campaign"},

	"POST /api/v1/caps/upload":   {"cap_file.upload", "cap_file"},
	"DELETE /api/v1/caps/:id":    {"cap_file.delete", "cap_file"},
	"POST /api/v1/scripts":       {"script.create", "script"},
	"PUT /api/v1/scripts/:id":    {"script.update", "script"},
	"DELETE /api/v1/scripts/:id": {"script.delete", "script"},

	"POST /api/v1/simulations":            {"simulation.create", "simulation"},
	"DELETE /api/v1/simulations/:id":      {"simulation.delete", "simulation"},
	"POST /api/v1/simulations/:id/pause":  {"simulation.pause", "simulation"},
	"POST /api/v1/simulations/:id/resume": {"simulation.resume", "simulation"},
	"POST /api/v1/simulations/:id/issues": {"simulation.add_issue", "simulation"},
	"POST /api/v1/locations/switches":     {"locations.import_switches", "location_table"},
	"POST /api/v1/locations/cells":        {"locations.import_cells", "location_table"},
	"PUT /api/v1/smsc/link":               {"smsc_link.switch", "smsc_link"},
	"PUT /api/v1/smsc/rate-cap":           {"smsc_link.rate_cap", "smsc_link"},
	"PUT /api/v1/settings":                {"settings.update", "settings"},
	"GET /api/v1/audit/export":            {"audit.export", "audit"},
}

type auditAction struct {
	Name, ObjectType string
}

// Keys handlers set on the request for its audit record.
const (
	auditObjectIDKey = "ota.audit.object_id"
	auditSummaryKey  = "ota.audit.summary"
	auditDetailsKey  = "ota.audit.details"
	auditDoneKey     = "ota.audit.done"
)

// auditObject names the object and says in a few words what changed. No key
// values, passwords or API keys.
func auditObject(c *gin.Context, _ string, id, summary string) {
	if id != "" {
		c.Set(auditObjectIDKey, id)
	}
	if summary != "" {
		c.Set(auditSummaryKey, summary)
	}
}

// auditDetails adds structured details (names and counts only).
func auditDetails(c *gin.Context, details map[string]any) {
	c.Set(auditDetailsKey, details)
}

// auditTrail is the middleware that records the request once it is answered.
func (a *API) auditTrail(c *gin.Context) {
	c.Next()
	if c.GetBool(auditDoneKey) {
		return
	}
	route := c.Request.Method + " " + c.FullPath()
	act, named := auditActions[route]
	if c.Request.Method == http.MethodGet || c.Request.Method == http.MethodHead {
		if !named {
			return
		}
	}
	status := c.Writer.Status()
	if status == http.StatusUnauthorized {
		return // nobody to name; failed sign-ins are recorded by signIn
	}
	if !named {
		act = auditAction{Name: route}
	}
	ev := auditEvent{Action: act.Name, ObjectType: act.ObjectType, Status: status, Outcome: outcomeOf(status)}
	if id, ok := c.Get(auditObjectIDKey); ok {
		ev.ObjectID, _ = id.(string)
	} else if id := c.Param("id"); id != "" {
		ev.ObjectID = id
	}
	ev.Summary = c.GetString(auditSummaryKey)
	if ev.Summary == "" && ev.Outcome != "ok" {
		ev.Summary = auditErrorText(c)
	}
	if d, ok := c.Get(auditDetailsKey); ok {
		ev.Details = d.(map[string]any)
	}
	a.recordAudit(c, ev)
}

func outcomeOf(status int) string {
	switch {
	case status == http.StatusForbidden:
		return "denied"
	case status >= 400:
		return "failed"
	}
	return "ok"
}

// auditErrorText is the error the request was answered with (never a body
// of the request).
func auditErrorText(c *gin.Context) string {
	if len(c.Errors) > 0 {
		return c.Errors.Last().Error()
	}
	return c.GetString("ota.error")
}

type auditEvent struct {
	ActorKind, ActorID, ActorName, ActorRole string
	Action, ObjectType, ObjectID             string
	Outcome                                  string
	Status                                   int
	Summary                                  string
	Details                                  map[string]any
	RemoteAddr                               string
}

// recordAudit writes the request's event, with the principal as actor.
func (a *API) recordAudit(c *gin.Context, ev auditEvent) {
	c.Set(auditDoneKey, true)
	p := currentPrincipal(c)
	if ev.ActorKind == "" {
		ev.ActorKind, ev.ActorID, ev.ActorName, ev.ActorRole = p.Kind, p.ID, p.Name, p.Role
		if ev.ActorKind == "" {
			ev.ActorKind = "anonymous"
		}
	}
	ev.RemoteAddr = c.ClientIP()
	a.writeAudit(context.WithoutCancel(c.Request.Context()), ev)
}

// auditAuth records a sign-in or setup attempt, with the name that was tried.
func (a *API) auditAuth(c *gin.Context, action, name, outcome string, status int, summary string) {
	p := currentPrincipal(c)
	ev := auditEvent{Action: action, ObjectType: "user", Outcome: outcome, Status: status, Summary: summary}
	if p.Kind != "" {
		ev.ActorKind, ev.ActorID, ev.ActorName, ev.ActorRole = p.Kind, p.ID, p.Name, p.Role
	} else {
		ev.ActorKind, ev.ActorName = "anonymous", name
	}
	a.recordAudit(c, ev)
}

// AuditEngine records something the engine did by itself (a scheduled
// start); a summary that starts with "Scheduled start failed" is a failure.
func AuditEngine(ctx context.Context, database *gorm.DB, logger *zap.Logger, action, objectType, objectID, summary string) {
	outcome := "ok"
	if strings.Contains(summary, "failed") {
		outcome = "failed"
	}
	(&API{db: database, logger: logger}).writeAudit(ctx, auditEvent{ActorKind: "engine", ActorName: "engine",
		Action: action, ObjectType: objectType, ObjectID: objectID, Outcome: outcome, Summary: summary})
}

func (a *API) writeAudit(ctx context.Context, ev auditEvent) {
	var details any
	if len(ev.Details) > 0 {
		b, err := json.Marshal(ev.Details)
		if err == nil {
			details = string(b)
		}
	}
	if len(ev.Summary) > 500 {
		ev.Summary = ev.Summary[:500]
	}
	err := a.db.WithContext(ctx).Exec(`INSERT INTO audit_events
		(actor_kind, actor_id, actor_name, actor_role, action, object_type, object_id, outcome, status, summary, details, remote_addr)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?::jsonb, ?)`,
		ev.ActorKind, ev.ActorID, ev.ActorName, ev.ActorRole, ev.Action, ev.ObjectType, ev.ObjectID, ev.Outcome,
		ev.Status, ev.Summary, details, ev.RemoteAddr).Error
	if err != nil {
		// The trail must not lose an event silently.
		a.logger.Error("audit event not stored", zap.String("action", ev.Action), zap.String("actor", ev.ActorName),
			zap.String("object_id", ev.ObjectID), zap.String("outcome", ev.Outcome), zap.Error(err))
	}
}

// ---- reading the trail (admin) ----

type auditRow struct {
	ID         int64           `json:"id"`
	At         time.Time       `json:"at"`
	ActorKind  string          `json:"actor_kind"`
	ActorID    string          `json:"actor_id"`
	ActorName  string          `json:"actor_name"`
	ActorRole  string          `json:"actor_role"`
	Action     string          `json:"action"`
	ObjectType string          `json:"object_type"`
	ObjectID   string          `json:"object_id"`
	Outcome    string          `json:"outcome"`
	Status     int             `json:"status"`
	Summary    string          `json:"summary"`
	Details    json.RawMessage `json:"details" gorm:"type:jsonb"`
	RemoteAddr string          `json:"remote_addr"`
}

// auditFilter reads the filters: actor, action (prefix, e.g. "campaign."),
// object_type, object_id, outcome, from, to (RFC 3339).
func auditFilter(c *gin.Context, q *gorm.DB) (*gorm.DB, error) {
	if v := strings.TrimSpace(c.Query("actor")); v != "" {
		q = q.Where("actor_name ILIKE ?", "%"+escapeLike(v)+"%")
	}
	if v := strings.TrimSpace(c.Query("action")); v != "" {
		q = q.Where("action LIKE ?", escapeLike(v)+"%")
	}
	if v := strings.TrimSpace(c.Query("object_type")); v != "" {
		q = q.Where("object_type = ?", v)
	}
	if v := strings.TrimSpace(c.Query("object_id")); v != "" {
		q = q.Where("object_id = ?", v)
	}
	if v := strings.TrimSpace(c.Query("outcome")); v != "" {
		q = q.Where("outcome = ?", v)
	}
	for _, f := range []struct{ name, op string }{{"from", ">="}, {"to", "<"}} {
		if v := c.Query(f.name); v != "" {
			t, err := time.Parse(time.RFC3339, v)
			if err != nil {
				return nil, errBadRequest("%s must be an RFC 3339 time.", f.name)
			}
			q = q.Where("at "+f.op+" ?", t)
		}
	}
	return q, nil
}

func (a *API) listAudit(c *gin.Context) {
	p, err := paging(c)
	if err != nil {
		a.fail(c, err)
		return
	}
	q, err := auditFilter(c, a.db.WithContext(c.Request.Context()).Table("audit_events"))
	if err != nil {
		a.fail(c, err)
		return
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		a.fail(c, err)
		return
	}
	var rows []auditRow
	if err := q.Order("at DESC, id DESC").Offset(p.offset()).Limit(p.Size).Find(&rows).Error; err != nil {
		a.fail(c, err)
		return
	}
	for i := range rows {
		rows[i].At = rows[i].At.UTC()
	}
	listResponse(c, rows, total, p)
}

// exportAudit streams the filtered trail as CSV, oldest first.
func (a *API) exportAudit(c *gin.Context) {
	q, err := auditFilter(c, a.db.WithContext(c.Request.Context()).Table("audit_events"))
	if err != nil {
		a.fail(c, err)
		return
	}
	rows, err := q.Order("at, id").Rows()
	if err != nil {
		a.fail(c, err)
		return
	}
	defer func() { _ = rows.Close() }()
	c.Header("Content-Type", "text/csv; charset=utf-8")
	c.Header("Content-Disposition", `attachment; filename="audit-`+time.Now().UTC().Format("20060102-150405")+`.csv"`)
	w := csv.NewWriter(c.Writer)
	_ = w.Write([]string{"id", "at", "actor_kind", "actor_name", "actor_role", "action", "object_type", "object_id",
		"outcome", "status", "summary", "details", "remote_addr"})
	for rows.Next() {
		var r auditRow
		if err := a.db.ScanRows(rows, &r); err != nil {
			a.logger.Error("audit export", zap.Error(err))
			return
		}
		_ = w.Write([]string{strconv.FormatInt(r.ID, 10), r.At.UTC().Format(time.RFC3339), r.ActorKind, r.ActorName,
			r.ActorRole, r.Action, r.ObjectType, r.ObjectID, r.Outcome, strconv.Itoa(r.Status), csvSafe(r.Summary),
			csvSafe(string(r.Details)), r.RemoteAddr})
	}
	w.Flush()
}

// csvSafe keeps a spreadsheet from reading a cell as a formula.
func csvSafe(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}
