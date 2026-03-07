package otamanager

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"ota-platform/internal/db"
	"ota-platform/pkg/hexutil"
)

// GetSystemHealth handles GET /api/v1/monitoring/health.
func (a *API) GetSystemHealth(c *gin.Context) {
	// Check database connectivity
	dbStatus := "up"
	sqlDB, err := a.db.DB()
	if err != nil {
		dbStatus = "down"
	} else if err := sqlDB.Ping(); err != nil {
		dbStatus = "down"
	}

	status := "healthy"
	httpStatus := http.StatusOK
	if dbStatus != "up" {
		status = "degraded"
		httpStatus = http.StatusServiceUnavailable
	}

	type healthComponent struct {
		Name      string  `json:"name"`
		Status    string  `json:"status"`
		Details   string  `json:"details,omitempty"`
		LatencyMs float64 `json:"latency_ms"`
	}

	// Measure database latency
	var dbLatencyMs float64
	if dbStatus == "up" {
		start := time.Now()
		_ = sqlDB.Ping()
		dbLatencyMs = float64(time.Since(start).Microseconds()) / 1000.0
	}

	components := []healthComponent{
		{
			Name:      "database",
			Status:    dbStatus,
			LatencyMs: dbLatencyMs,
		},
	}

	c.JSON(httpStatus, gin.H{
		"status":     status,
		"timestamp":  time.Now().UTC(),
		"components": components,
	})
}

// ListMessages handles GET /api/v1/monitoring/messages with filters and pagination.
func (a *API) ListMessages(c *gin.Context) {
	page, pageSize, offset := paginationParams(c)

	query := a.db.Model(&db.MessageLog{})

	if direction := c.Query("direction"); direction != "" {
		query = query.Where("direction = ?", direction)
	}
	if msisdn := c.Query("msisdn"); msisdn != "" {
		query = query.Where("card_id IN (SELECT id FROM cards WHERE msisdn = ?)", msisdn)
	}
	if campaignID := c.Query("campaign_id"); campaignID != "" {
		query = query.Where("campaign_id = ?", campaignID)
	}
	if status := c.Query("status"); status != "" {
		query = query.Where("status = ?", status)
	}
	// Accept both "from" and "date_from" as aliases
	fromParam := c.Query("from")
	if fromParam == "" {
		fromParam = c.Query("date_from")
	}
	if fromParam != "" {
		t, err := time.Parse(time.RFC3339, fromParam)
		if err == nil {
			query = query.Where("created_at >= ?", t)
		}
	}
	// Accept both "to" and "date_to" as aliases
	toParam := c.Query("to")
	if toParam == "" {
		toParam = c.Query("date_to")
	}
	if toParam != "" {
		t, err := time.Parse(time.RFC3339, toParam)
		if err == nil {
			query = query.Where("created_at <= ?", t)
		}
	}

	var total int64
	if err := query.Count(&total).Error; err != nil {
		a.logger.Error("failed to count messages", zap.Error(err))
		errorResponse(c, http.StatusInternalServerError, "failed to count messages")
		return
	}

	var messages []db.MessageLog
	if err := query.
		Preload("Card").
		Order("created_at DESC").
		Offset(offset).
		Limit(pageSize).
		Find(&messages).Error; err != nil {
		a.logger.Error("failed to list messages", zap.Error(err))
		errorResponse(c, http.StatusInternalServerError, "failed to list messages")
		return
	}

	paginatedResponse(c, http.StatusOK, messages, total, page, pageSize)
}

// GetMessage handles GET /api/v1/monitoring/messages/:id with hex payloads.
func (a *API) GetMessage(c *gin.Context) {
	id, ok := parseUUID(c, "id")
	if !ok {
		return
	}

	var msg db.MessageLog
	if err := a.db.
		Preload("Card").
		Preload("Campaign").
		First(&msg, "id = ?", id).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			errorResponse(c, http.StatusNotFound, "message not found")
			return
		}
		a.logger.Error("failed to get message", zap.Error(err))
		errorResponse(c, http.StatusInternalServerError, "failed to get message")
		return
	}

	// Build detailed response with hex payloads
	response := gin.H{
		"id":              msg.ID,
		"campaign_id":     msg.CampaignID,
		"card_id":         msg.CardID,
		"direction":       msg.Direction,
		"status":          msg.Status,
		"smpp_message_id": msg.SMPPMessageID,
		"dlr_status":      msg.DLRStatus,
		"por_status_code": msg.PORStatusCode,
		"created_at":      msg.CreatedAt,
		"updated_at":      msg.UpdatedAt,
		"card":            msg.Card,
		"campaign":        msg.Campaign,
	}

	if len(msg.RawPayload) > 0 {
		response["raw_payload_hex"] = hexutil.Encode(msg.RawPayload)
	}
	if len(msg.SecuredPayload) > 0 {
		response["secured_payload_hex"] = hexutil.Encode(msg.SecuredPayload)
	}
	if len(msg.PORData) > 0 {
		response["por_data_hex"] = hexutil.Encode(msg.PORData)
	}

	c.JSON(http.StatusOK, gin.H{"data": response})
}

// GetErrorSummary handles GET /api/v1/monitoring/errors.
// Aggregates errors by type from message_log.
func (a *API) GetErrorSummary(c *gin.Context) {
	type errorCount struct {
		Status string `json:"status"`
		Count  int64  `json:"count"`
	}

	var statusErrors []errorCount
	a.db.Model(&db.MessageLog{}).
		Select("status, count(*) as count").
		Where("status IN ('send_failed', 'failed')").
		Group("status").
		Scan(&statusErrors)

	type dlrErrorCount struct {
		DLRStatus string `json:"dlr_status"`
		Count     int64  `json:"count"`
	}

	var dlrErrors []dlrErrorCount
	a.db.Model(&db.MessageLog{}).
		Select("dlr_status, count(*) as count").
		Where("dlr_status IN ('FAILED', 'UNDELIV', 'EXPIRED', 'DELETED', 'REJECTD')").
		Group("dlr_status").
		Scan(&dlrErrors)

	type porErrorCount struct {
		PORStatusCode int16 `json:"por_status_code"`
		Count         int64 `json:"count"`
	}

	var porErrors []porErrorCount
	a.db.Model(&db.MessageLog{}).
		Select("por_status_code, count(*) as count").
		Where("por_status_code IS NOT NULL AND por_status_code != 0").
		Group("por_status_code").
		Scan(&porErrors)

	// Campaign card failures
	type campaignErrorCount struct {
		CampaignID   string `json:"campaign_id"`
		CampaignName string `json:"campaign_name"`
		FailedCount  int64  `json:"failed_count"`
	}

	var campaignErrors []campaignErrorCount
	a.db.Raw(`
		SELECT cc.campaign_id, c.name AS campaign_name, COUNT(*) AS failed_count
		FROM campaign_cards cc
		JOIN campaigns c ON c.id = cc.campaign_id
		WHERE cc.status = 'failed'
		GROUP BY cc.campaign_id, c.name
		ORDER BY failed_count DESC
		LIMIT 20
	`).Scan(&campaignErrors)

	if statusErrors == nil {
		statusErrors = []errorCount{}
	}
	if dlrErrors == nil {
		dlrErrors = []dlrErrorCount{}
	}
	if porErrors == nil {
		porErrors = []porErrorCount{}
	}
	if campaignErrors == nil {
		campaignErrors = []campaignErrorCount{}
	}

	c.JSON(http.StatusOK, gin.H{
		"status_errors":   statusErrors,
		"dlr_errors":      dlrErrors,
		"por_errors":      porErrors,
		"campaign_errors": campaignErrors,
	})
}

// GetSettings handles GET /api/v1/settings.
func (a *API) GetSettings(c *gin.Context) {
	// Return platform-level settings. For now, these are read from context or defaults.
	// In a full implementation these would be stored in a settings table.
	settings := gin.H{
		"sms_gateway": gin.H{
			"type":    "smpp",
			"host":    "",
			"port":    2775,
			"enabled": true,
		},
		"kafka": gin.H{
			"brokers": []string{},
			"enabled": true,
		},
		"ota": gin.H{
			"default_max_retries":    3,
			"default_max_concat_sms": 7,
			"default_buffer_size":    180,
		},
	}

	c.JSON(http.StatusOK, gin.H{"data": settings})
}

// UpdateSettings handles PUT /api/v1/settings.
func (a *API) UpdateSettings(c *gin.Context) {
	var settings map[string]interface{}
	if err := c.ShouldBindJSON(&settings); err != nil {
		errorResponse(c, http.StatusBadRequest, err.Error())
		return
	}

	// In a full implementation, persist settings to a database table.
	// For now, acknowledge receipt.
	a.logger.Info("settings update received", zap.Any("settings", settings))

	c.JSON(http.StatusOK, gin.H{
		"message": "settings updated",
		"data":    settings,
	})
}
