package controlplane

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"ota-platform/internal/db"
	"ota-platform/internal/store"
)

func (a *API) getDashboardKPIs(c *gin.Context) {
	ctx := c.Request.Context()
	now := time.Now().UTC()
	var cards, campaigns, active int64
	if err := a.db.WithContext(ctx).Model(&db.Card{}).Count(&cards).Error; err != nil {
		a.fail(c, err)
		return
	}
	if err := a.db.WithContext(ctx).Model(&db.Campaign{}).Count(&campaigns).Error; err != nil {
		a.fail(c, err)
		return
	}
	if err := a.db.WithContext(ctx).Model(&db.Campaign{}).Where("status IN ?", []string{"running", "paused", "scheduled"}).Count(&active).Error; err != nil {
		a.fail(c, err)
		return
	}
	day, err := a.query.MessageMetrics(ctx, now.Add(-24*time.Hour))
	if err != nil {
		a.fail(c, err)
		return
	}
	today, err := a.query.MessageMetrics(ctx, now.Truncate(24*time.Hour))
	if err != nil {
		a.fail(c, err)
		return
	}
	var successRate float64
	if day.MT > 0 {
		successRate = float64(day.Delivered) / float64(day.MT) * 100
	}
	single(c, http.StatusOK, gin.H{
		"total_cards":          cards,
		"active_campaigns":     active,
		"total_campaigns":      campaigns,
		"messages_today":       today.Total,
		"mt_messages":          day.MT,
		"mo_messages":          day.MO,
		"delivered_messages":   day.Delivered,
		"undelivered_messages": day.Undelivered,
		"unknown_messages":     day.Unknown,
		"success_rate":         successRate,
	})
}

func (a *API) getRecentActivity(c *gin.Context) {
	msgs, err := a.query.RecentActivity(c.Request.Context(), 50)
	if err != nil {
		a.fail(c, err)
		return
	}
	type entry struct {
		ID            uuid.UUID  `json:"id"`
		CampaignID    *uuid.UUID `json:"campaign_id"`
		CardID        uuid.UUID  `json:"card_id"`
		MSISDN        string     `json:"msisdn"`
		ICCID         string     `json:"iccid"`
		Direction     string     `json:"direction"`
		Status        string     `json:"status"`
		DLRStatus     *string    `json:"dlr_status"`
		PoRStatusCode *int       `json:"por_status_code"`
		CreatedAt     time.Time  `json:"created_at"`
		UpdatedAt     time.Time  `json:"updated_at"`
	}
	out := make([]entry, 0, len(msgs))
	for _, m := range msgs {
		e := entry{ID: m.ID, CampaignID: m.CampaignID, CardID: m.CardID, MSISDN: m.MSISDN, ICCID: m.ICCID,
			Direction: m.Direction, Status: m.Status, DLRStatus: m.DLRStatus, CreatedAt: m.CreatedAt.UTC(), UpdatedAt: m.UpdatedAt.UTC()}
		if por := normalizePoR(m.PoR); por != nil {
			code := por.StatusCode
			e.PoRStatusCode = &code
		}
		out = append(out, e)
	}
	single(c, http.StatusOK, out)
}

func (a *API) getSMSThroughput(c *gin.Context) {
	campaignID, err := queryUUID(c, "campaign_id")
	if err != nil {
		a.fail(c, err)
		return
	}
	var points []store.ThroughputPoint
	if campaignID != nil {
		points, err = a.query.CampaignThroughput(c.Request.Context(), *campaignID, time.Now().UTC().Add(-24*time.Hour))
	} else {
		points, err = a.query.MinuteThroughput(c.Request.Context())
	}
	if err != nil {
		a.fail(c, err)
		return
	}
	if points == nil {
		points = []store.ThroughputPoint{}
	}
	single(c, http.StatusOK, points)
}
