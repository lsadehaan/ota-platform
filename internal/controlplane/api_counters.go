package controlplane

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"ota-platform/internal/db"
)

// Replay counters per card and application (TS 102 225 CNTR): what the
// engine will send next, what the card said in its last answer, and a resync
// when the two are out of step.

// maxCounter is the largest 5-byte counter.
const maxCounter = 1<<40 - 1

// PoR status codes of a counter out of step (TS 102 225 table 5).
var counterStatuses = map[int]bool{0x02: true, 0x03: true, 0x04: true}

type lastPoRView struct {
	Counter    string    `json:"counter"` // 10 hex digits, as in the PoR
	StatusCode int       `json:"status_code"`
	StatusText string    `json:"status_text"`
	At         time.Time `json:"at"`
}

type counterView struct {
	ApplicationID   uuid.UUID `json:"application_id"`
	ApplicationName string    `json:"application_name"`
	TAR             string    `json:"tar"`
	CounterMode     string    `json:"counter_mode"`
	// Counter is the last value the engine reserved; the next command uses
	// a higher one.
	Counter    int64        `json:"counter"`
	CounterHex string       `json:"counter_hex"`
	LastPoR    *lastPoRView `json:"last_por"`
	// OutOfStep: the card's last answer refused the counter.
	OutOfStep bool `json:"out_of_step"`
}

// countersView is answered as {data: [applications], time_floor, busy}.
type countersView struct {
	// TimeFloor: ENGINE_COUNTER_FLOOR=unix_time, new counters are at least
	// the current unix time, so a resync below it has no effect.
	TimeFloor bool
	// Busy names the running or paused campaign the card is in; no resync
	// until it ends.
	Busy         string
	Applications []counterView
}

func writeCounters(c *gin.Context, v countersView) {
	c.JSON(http.StatusOK, gin.H{"data": v.Applications, "time_floor": v.TimeFloor, "busy": v.Busy})
}

func counterHex(n int64) string { return fmt.Sprintf("%010x", n) }

// cardBusy names a running or paused campaign that targets the card.
func (a *API) cardBusy(tx *gorm.DB, cardID uuid.UUID) (string, error) {
	var names []string
	err := tx.Raw(`SELECT c.name FROM campaign_targets t JOIN campaigns c ON c.id = t.campaign_id
		WHERE t.card_id = ? AND c.status IN ('running', 'paused') ORDER BY c.created_at LIMIT 1`, cardID).Scan(&names).Error
	if err != nil || len(names) == 0 {
		return "", err
	}
	return names[0], nil
}

// lastPoRs reads a card's messages from the newest back, until it has an
// answer of each application, at most to the card's creation.
const lastPoRs = `
	SELECT l.por, l.sent_at AS created_at
	FROM (SELECT DISTINCT encode(tar, 'hex') AS tar FROM applications WHERE profile_id = ?) a
	CROSS JOIN LATERAL (
		SELECT e.por, b.sent_at FROM message_events b
		CROSS JOIN LATERAL (
			SELECT por FROM message_events e
			WHERE e.message_id = b.message_id AND e.sent_at = b.sent_at AND lower(e.por->>'tar') = a.tar LIMIT 1) e
		WHERE b.event = 0 AND b.card_id = ? AND b.sent_at >= ?
		ORDER BY b.sent_at DESC LIMIT 1) l`

// countersOf builds the card's counter view.
func (a *API) countersOf(c *gin.Context, card db.Card) (countersView, error) {
	ctx := c.Request.Context()
	tx := a.db.WithContext(ctx)
	var apps []db.Application
	if err := tx.Where("profile_id = ?", card.ProfileID).Order("tar").Find(&apps).Error; err != nil {
		return countersView{}, err
	}
	values := map[string]int64{}
	if a.counterRead != nil {
		recs, err := a.counterRead.GetCountersByCard(ctx, card.ID.String())
		if err != nil {
			return countersView{}, err
		}
		for _, r := range recs {
			values[r.ApplicationID] = r.CounterValue
		}
	}
	// The card's last answer per TAR.
	var pors []struct {
		PoR       json.RawMessage `gorm:"column:por"`
		CreatedAt time.Time       `gorm:"column:created_at"`
	}
	if err := tx.Raw(lastPoRs, card.ProfileID, card.ID, card.CreatedAt.Add(-time.Hour)).Scan(&pors).Error; err != nil {
		return countersView{}, err
	}
	last := map[string]*lastPoRView{}
	for _, p := range pors {
		por := normalizePoR(p.PoR)
		if por == nil {
			continue
		}
		last[strings.ToLower(por.TAR)] = &lastPoRView{Counter: por.Counter, StatusCode: por.StatusCode, StatusText: por.StatusText, At: p.CreatedAt.UTC()}
	}
	busy, err := a.cardBusy(tx, card.ID)
	if err != nil {
		return countersView{}, err
	}
	out := countersView{TimeFloor: os.Getenv("ENGINE_COUNTER_FLOOR") == "unix_time", Busy: busy, Applications: make([]counterView, 0, len(apps))}
	for _, app := range apps {
		tar := lowerHex(app.TAR)
		v := counterView{ApplicationID: app.ID, ApplicationName: app.Name, TAR: tar, CounterMode: app.CounterMode,
			Counter: values[app.ID.String()], LastPoR: last[tar]}
		v.CounterHex = counterHex(v.Counter)
		v.OutOfStep = v.LastPoR != nil && counterStatuses[v.LastPoR.StatusCode]
		out.Applications = append(out.Applications, v)
	}
	return out, nil
}

// getCardCounters: GET /cards/:id/counters, one entry per application of
// the card's profile.
func (a *API) getCardCounters(c *gin.Context) {
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	card, err := a.loadCard(c.Request.Context(), id)
	if err != nil {
		a.fail(c, err)
		return
	}
	v, err := a.countersOf(c, card)
	if err != nil {
		a.fail(c, err)
		return
	}
	writeCounters(c, v)
}

// parseCounter reads a counter as a decimal number or as 10 hex digits.
func parseCounter(raw json.RawMessage) (int64, error) {
	var n int64
	if err := json.Unmarshal(raw, &n); err == nil {
		return n, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return 0, errors.New("not a number or a hex string")
	}
	s = strings.ReplaceAll(strings.TrimSpace(s), " ", "")
	if len(s) != 10 {
		return 0, errors.New("a hex counter has 10 digits (5 bytes)")
	}
	return strconv.ParseInt(s, 16, 64)
}

// resyncCardCounter: PUT /cards/:id/counters/:appId {counter: n | "hex"}. Sets
// the last counter the card has seen for the application, so the next command
// uses counter + 1: higher to catch up with a card that is ahead (PoR
// "counter low"), lower for a card in COUNTER_MUST_BE_ONE_HIGHER mode after a
// gap. Not while the card is in a running or paused campaign.
func (a *API) resyncCardCounter(c *gin.Context) {
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	appID, err := pathUUID(c, "appId")
	if err != nil {
		a.fail(c, err)
		return
	}
	var req struct {
		Counter json.RawMessage `json:"counter"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || len(req.Counter) == 0 {
		a.fail(c, errBadRequest("The body must be JSON with counter (a number, or 10 hex digits)."))
		return
	}
	value, err := parseCounter(req.Counter)
	if err != nil || value < 0 || value > maxCounter {
		a.fail(c, errInvalid("counter must be 0 to %d (10 hex digits at most ffffffffff).", int64(maxCounter)))
		return
	}
	ctx := c.Request.Context()
	card, err := a.loadCard(ctx, id)
	if err != nil {
		a.fail(c, err)
		return
	}
	var app db.Application
	if err := a.db.WithContext(ctx).First(&app, "id = ? AND profile_id = ?", appID, card.ProfileID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			a.fail(c, errNotFound("The card's profile has no application with this ID."))
			return
		}
		a.fail(c, err)
		return
	}
	var before int64
	err = a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Serialise with the allocator, which updates the same row.
		if err := tx.Raw(`SELECT counter_value FROM card_counters WHERE card_id = ? AND application_id = ? FOR UPDATE`,
			id, appID).Scan(&before).Error; err != nil {
			return err
		}
		busy, err := a.cardBusy(tx, id)
		if err != nil {
			return err
		}
		if busy != "" {
			return errConflict("The card is in campaign %q, which is running or paused; resync the counter once it has ended.", busy)
		}
		return tx.Exec(`INSERT INTO card_counters (card_id, application_id, counter_value) VALUES (?, ?, ?)
			ON CONFLICT (card_id, application_id) DO UPDATE SET counter_value = EXCLUDED.counter_value`, id, appID, value).Error
	})
	if err != nil {
		a.fail(c, err)
		return
	}
	if err := a.evictCounters(ctx, id.String()); err != nil {
		a.logger.Warn("counter not confirmed by every engine", zap.Error(err))
		a.fail(c, errConflict("The counter is stored, but not every engine confirmed it. Set it again."))
		return
	}
	auditObject(c, "card", id.String(), fmt.Sprintf("Counter of %s (TAR %s) on %s: %s → %s", app.Name, lowerHex(app.TAR),
		card.ICCID, counterHex(before), counterHex(value)))
	auditDetails(c, map[string]any{"application": app.Name, "tar": lowerHex(app.TAR), "from": counterHex(before), "to": counterHex(value)})
	v, err := a.countersOf(c, card)
	if err != nil {
		a.fail(c, err)
		return
	}
	writeCounters(c, v)
}
