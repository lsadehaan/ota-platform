package otamanager

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"ota-platform/internal/db"
)

// GetDashboardKPIs handles GET /api/v1/dashboard/kpis.
func (a *API) GetDashboardKPIs(c *gin.Context) {
	// Attempt to refresh the materialized view (best-effort, non-blocking)
	if err := a.db.Exec("REFRESH MATERIALIZED VIEW CONCURRENTLY dashboard_kpis").Error; err != nil {
		if err2 := a.db.Exec("REFRESH MATERIALIZED VIEW dashboard_kpis").Error; err2 != nil {
			a.logger.Warn("failed to refresh dashboard_kpis materialized view",
				zap.Error(err2),
			)
		}
	}

	var kpi db.DashboardKPI
	if err := a.db.First(&kpi).Error; err != nil {
		a.logger.Warn("materialized view query failed, computing KPIs from tables", zap.Error(err))
		kpi = a.computeKPIsFromTables()
	}

	c.JSON(http.StatusOK, gin.H{"data": kpi})
}

// GetRecentActivity handles GET /api/v1/dashboard/activity.
// Returns the last 50 message_log entries with card info.
func (a *API) GetRecentActivity(c *gin.Context) {
	var messages []db.MessageLog
	if err := a.db.
		Preload("Card").
		Order("created_at DESC").
		Limit(50).
		Find(&messages).Error; err != nil {
		a.logger.Error("failed to get recent activity", zap.Error(err))
		errorResponse(c, http.StatusInternalServerError, "failed to get recent activity")
		return
	}

	type activityEntry struct {
		ID            string     `json:"id"`
		CampaignID    *string    `json:"campaign_id,omitempty"`
		CardID        string     `json:"card_id"`
		MSISDN        string     `json:"msisdn"`
		ICCID         string     `json:"iccid"`
		Direction     string     `json:"direction"`
		Status        string     `json:"status"`
		DLRStatus     *string    `json:"dlr_status,omitempty"`
		PORStatusCode *int16     `json:"por_status_code,omitempty"`
		CreatedAt     time.Time  `json:"created_at"`
		UpdatedAt     time.Time  `json:"updated_at"`
	}

	result := make([]activityEntry, 0, len(messages))
	for _, m := range messages {
		entry := activityEntry{
			ID:            m.ID.String(),
			CardID:        m.CardID.String(),
			MSISDN:        m.Card.MSISDN,
			ICCID:         m.Card.ICCID,
			Direction:     m.Direction,
			Status:        m.Status,
			DLRStatus:     m.DLRStatus,
			PORStatusCode: m.PORStatusCode,
			CreatedAt:     m.CreatedAt,
			UpdatedAt:     m.UpdatedAt,
		}
		if m.CampaignID != nil {
			s := m.CampaignID.String()
			entry.CampaignID = &s
		}
		result = append(result, entry)
	}

	c.JSON(http.StatusOK, gin.H{"data": result})
}

// GetSMSThroughput handles GET /api/v1/dashboard/sms-throughput.
// Returns hourly SMS throughput broken down by sent/delivered/failed for the last 24 hours.
func (a *API) GetSMSThroughput(c *gin.Context) {
	type throughputPoint struct {
		Timestamp time.Time `json:"timestamp"`
		Sent      int64     `json:"sent"`
		Delivered int64     `json:"delivered"`
		Failed    int64     `json:"failed"`
	}

	var results []throughputPoint

	// Query sent (MT), delivered, and failed counts per hour in a single query
	err := a.db.Raw(`
		SELECT
			date_trunc('hour', created_at) AS timestamp,
			COUNT(*) FILTER (WHERE direction = 'MT') AS sent,
			COUNT(*) FILTER (WHERE dlr_status = 'DELIVRD') AS delivered,
			COUNT(*) FILTER (WHERE status IN ('failed', 'send_failed') OR dlr_status IN ('FAILED', 'UNDELIV', 'EXPIRED', 'DELETED', 'REJECTD')) AS failed
		FROM message_log
		WHERE created_at >= NOW() - INTERVAL '24 hours'
		GROUP BY date_trunc('hour', created_at)
		ORDER BY timestamp ASC
	`).Scan(&results).Error

	if err != nil {
		a.logger.Error("failed to get SMS throughput", zap.Error(err))
		errorResponse(c, http.StatusInternalServerError, "failed to get SMS throughput")
		return
	}

	if results == nil {
		results = []throughputPoint{}
	}

	c.JSON(http.StatusOK, gin.H{"data": results})
}

// computeKPIsFromTables calculates KPIs directly from the underlying tables
// as a fallback when the materialized view is unavailable.
func (a *API) computeKPIsFromTables() db.DashboardKPI {
	var kpi db.DashboardKPI

	// Card counts
	a.db.Model(&db.Card{}).Count(&kpi.TotalCards)
	a.db.Model(&db.Card{}).Where("status = 'active'").Count(&kpi.ActiveCards)
	a.db.Model(&db.Card{}).Where("status = 'inactive'").Count(&kpi.InactiveCards)
	a.db.Model(&db.Card{}).Where("status = 'blocked'").Count(&kpi.BlockedCards)

	// Campaign counts
	a.db.Model(&db.Campaign{}).Count(&kpi.TotalCampaigns)
	a.db.Model(&db.Campaign{}).Where("status = 'running'").Count(&kpi.RunningCampaigns)
	a.db.Model(&db.Campaign{}).Where("status IN ('completed','completed_with_errors')").Count(&kpi.CompletedCampaigns)
	a.db.Model(&db.Campaign{}).Where("status = 'failed'").Count(&kpi.FailedCampaigns)

	// Message counts
	a.db.Model(&db.MessageLog{}).Count(&kpi.TotalMessages)
	a.db.Model(&db.MessageLog{}).Where("direction = 'MT'").Count(&kpi.MTMessages)
	a.db.Model(&db.MessageLog{}).Where("direction = 'MO'").Count(&kpi.MOMessages)
	a.db.Model(&db.MessageLog{}).Where("dlr_status = 'DELIVRD'").Count(&kpi.DeliveredMessages)
	a.db.Model(&db.MessageLog{}).Where("dlr_status IN ('FAILED','UNDELIV','EXPIRED','DELETED','REJECTD')").Count(&kpi.UndeliveredMessages)

	// Asset counts
	a.db.Model(&db.CAPFile{}).Count(&kpi.TotalCAPFiles)
	a.db.Model(&db.Script{}).Count(&kpi.TotalScripts)

	kpi.RefreshedAt = time.Now()

	return kpi
}
