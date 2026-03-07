package otamanager

import (
	"encoding/hex"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"ota-platform/internal/db"
	"ota-platform/pkg/hexutil"
)

// CreateCampaignRequest is the request body for POST /api/v1/campaigns.
type CreateCampaignRequest struct {
	Name              string           `json:"name" binding:"required"`
	CampaignType      string           `json:"campaign_type"`
	Type              string           `json:"type"`
	CardIDs           []string         `json:"card_ids"`
	ProfileID         string           `json:"profile_id"`
	CardGroupID       string           `json:"card_group_id"`
	CAPFileID         string           `json:"cap_file_id"`
	ScriptID          string           `json:"script_id"`
	MaxRetries        int              `json:"max_retries"`
	ThrottleSMSPerSec int              `json:"throttle_sms_per_sec"`
	MaxConcatOverride int              `json:"max_concat_override"`
	ScheduledAt       string           `json:"scheduled_at"`
	Commands          []CommandRequest `json:"commands"`
	StartImmediately  bool             `json:"start_immediately"`
	// Type-specific parameters sent by frontend wizard
	MaxBlockSize     int    `json:"max_block_size"`
	LoadFileAID      string `json:"load_file_aid"`
	ModuleAID        string `json:"module_aid"`
	AppAID           string `json:"app_aid"`
	InstallPrivileges string `json:"install_privileges"`
	STKParams        string `json:"stk_params"`
	DeleteAID        string `json:"delete_aid"`
	DeleteRelated    bool   `json:"delete_related"`
	ScriptHex        string `json:"script_hex"`
	TAR              string `json:"tar"`
}

// CommandRequest represents a single command within a campaign creation request.
type CommandRequest struct {
	ApplicationID  string `json:"application_id" binding:"required"`
	Script         string `json:"script" binding:"required"`
	Sequence       int    `json:"sequence" binding:"required"`
	ExpectResponse bool   `json:"expect_response"`
}

// ListCampaigns handles GET /api/v1/campaigns with pagination, status filter, and search.
func (a *API) ListCampaigns(c *gin.Context) {
	page, pageSize, offset := paginationParams(c)

	query := a.db.Model(&db.Campaign{})

	if status := c.Query("status"); status != "" {
		query = query.Where("status = ?", status)
	}
	if search := c.Query("search"); search != "" {
		query = query.Where("name ILIKE ?", "%"+search+"%")
	}

	var total int64
	if err := query.Count(&total).Error; err != nil {
		a.logger.Error("failed to count campaigns", zap.Error(err))
		errorResponse(c, http.StatusInternalServerError, "failed to count campaigns")
		return
	}

	var campaigns []db.Campaign
	if err := query.
		Order("created_at DESC").
		Offset(offset).
		Limit(pageSize).
		Find(&campaigns).Error; err != nil {
		a.logger.Error("failed to list campaigns", zap.Error(err))
		errorResponse(c, http.StatusInternalServerError, "failed to list campaigns")
		return
	}

	paginatedResponse(c, http.StatusOK, campaigns, total, page, pageSize)
}

// CreateCampaign handles POST /api/v1/campaigns.
func (a *API) CreateCampaign(c *gin.Context) {
	var req CreateCampaignRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		errorResponse(c, http.StatusBadRequest, err.Error())
		return
	}

	// Accept "type" as alias for "campaign_type"
	if req.CampaignType == "" && req.Type != "" {
		req.CampaignType = req.Type
	}
	if req.CampaignType == "" {
		errorResponse(c, http.StatusBadRequest, "campaign_type or type is required")
		return
	}

	// Auto-generate a placeholder command when the frontend sends type-specific
	// parameters instead of an explicit commands array.
	if len(req.Commands) == 0 {
		placeholder := CommandRequest{
			Sequence:       1,
			ExpectResponse: true,
		}
		switch req.CampaignType {
		case "install_applet":
			placeholder.ApplicationID = "00000000-0000-0000-0000-000000000000"
			script := "install"
			if req.LoadFileAID != "" {
				script += ":load_file_aid=" + req.LoadFileAID
			}
			if req.ModuleAID != "" {
				script += ":module_aid=" + req.ModuleAID
			}
			if req.AppAID != "" {
				script += ":app_aid=" + req.AppAID
			}
			if req.InstallPrivileges != "" {
				script += ":privileges=" + req.InstallPrivileges
			}
			if req.STKParams != "" {
				script += ":stk_params=" + req.STKParams
			}
			placeholder.Script = hex.EncodeToString([]byte(script))
		case "delete_applet":
			placeholder.ApplicationID = "00000000-0000-0000-0000-000000000000"
			script := "delete"
			if req.DeleteAID != "" {
				script += ":aid=" + req.DeleteAID
			}
			if req.DeleteRelated {
				script += ":related=true"
			}
			placeholder.Script = hex.EncodeToString([]byte(script))
		case "send_script":
			placeholder.ApplicationID = "00000000-0000-0000-0000-000000000000"
			if req.ScriptHex != "" {
				placeholder.Script = req.ScriptHex
			} else {
				placeholder.Script = hex.EncodeToString([]byte("noop"))
			}
		case "custom_apdu":
			placeholder.ApplicationID = "00000000-0000-0000-0000-000000000000"
			placeholder.Script = hex.EncodeToString([]byte("custom"))
		default:
			placeholder.ApplicationID = "00000000-0000-0000-0000-000000000000"
			placeholder.Script = hex.EncodeToString([]byte("placeholder"))
		}
		req.Commands = []CommandRequest{placeholder}
	}

	campaign := db.Campaign{
		Name:         req.Name,
		CampaignType: req.CampaignType,
		Status:       "pending",
		MaxRetries:   req.MaxRetries,
	}

	if req.ThrottleSMSPerSec > 0 {
		v := req.ThrottleSMSPerSec
		campaign.ThrottleSMSPerSec = &v
	}
	if req.MaxConcatOverride > 0 {
		v := req.MaxConcatOverride
		campaign.MaxConcatOverride = &v
	}

	if req.CAPFileID != "" {
		capID, err := uuid.Parse(req.CAPFileID)
		if err != nil {
			errorResponse(c, http.StatusBadRequest, "invalid cap_file_id")
			return
		}
		campaign.CAPFileID = &capID
	}

	if req.ScriptID != "" {
		scriptID, err := uuid.Parse(req.ScriptID)
		if err != nil {
			errorResponse(c, http.StatusBadRequest, "invalid script_id")
			return
		}
		campaign.ScriptID = &scriptID
	}

	if req.ScheduledAt != "" {
		t, err := time.Parse(time.RFC3339, req.ScheduledAt)
		if err != nil {
			errorResponse(c, http.StatusBadRequest, "invalid scheduled_at format, use RFC3339")
			return
		}
		campaign.ScheduledAt = &t
	}

	// Resolve target cards
	var cardIDs []uuid.UUID

	// Explicit card IDs
	for _, idStr := range req.CardIDs {
		id, err := uuid.Parse(idStr)
		if err != nil {
			errorResponse(c, http.StatusBadRequest, "invalid card_id: "+idStr)
			return
		}
		cardIDs = append(cardIDs, id)
	}

	// Cards by profile
	if req.ProfileID != "" {
		profileID, err := uuid.Parse(req.ProfileID)
		if err != nil {
			errorResponse(c, http.StatusBadRequest, "invalid profile_id")
			return
		}
		var profileCards []db.Card
		if err := a.db.Where("profile_id = ? AND status = 'active'", profileID).Find(&profileCards).Error; err != nil {
			a.logger.Error("failed to fetch profile cards", zap.Error(err))
			errorResponse(c, http.StatusInternalServerError, "failed to fetch profile cards")
			return
		}
		for _, card := range profileCards {
			cardIDs = append(cardIDs, card.ID)
		}
	}

	// Cards by group
	if req.CardGroupID != "" {
		groupID, err := uuid.Parse(req.CardGroupID)
		if err != nil {
			errorResponse(c, http.StatusBadRequest, "invalid card_group_id")
			return
		}
		var members []db.CardGroupMember
		if err := a.db.Where("card_group_id = ?", groupID).Find(&members).Error; err != nil {
			a.logger.Error("failed to fetch group members", zap.Error(err))
			errorResponse(c, http.StatusInternalServerError, "failed to fetch group members")
			return
		}
		for _, m := range members {
			cardIDs = append(cardIDs, m.CardID)
		}
	}

	// Deduplicate card IDs
	seen := make(map[uuid.UUID]bool)
	var uniqueCardIDs []uuid.UUID
	for _, id := range cardIDs {
		if !seen[id] {
			seen[id] = true
			uniqueCardIDs = append(uniqueCardIDs, id)
		}
	}

	if len(uniqueCardIDs) == 0 {
		errorResponse(c, http.StatusBadRequest, "no target cards specified")
		return
	}

	// Use a transaction for campaign + commands + cards
	err := a.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&campaign).Error; err != nil {
			return err
		}

		// Create campaign commands
		for _, cmdInput := range req.Commands {
			appID, err := uuid.Parse(cmdInput.ApplicationID)
			if err != nil {
				return err
			}
			scriptBytes, err := hexutil.Decode(cmdInput.Script)
			if err != nil {
				return err
			}
			cmd := db.CampaignCommand{
				CampaignID:     campaign.ID,
				Sequence:       cmdInput.Sequence,
				ApplicationID:  appID,
				Script:         scriptBytes,
				ExpectResponse: cmdInput.ExpectResponse,
			}
			if err := tx.Create(&cmd).Error; err != nil {
				return err
			}
		}

		// Create campaign cards
		for _, cardID := range uniqueCardIDs {
			cc := db.CampaignCard{
				CampaignID:  campaign.ID,
				CardID:      cardID,
				Status:      "pending",
				CurrentStep: req.Commands[0].Sequence,
			}
			if err := tx.Create(&cc).Error; err != nil {
				return err
			}
		}

		return nil
	})

	if err != nil {
		a.logger.Error("failed to create campaign", zap.Error(err))
		errorResponse(c, http.StatusInternalServerError, "failed to create campaign")
		return
	}

	// Reload with associations
	a.db.Preload("CampaignCommands").First(&campaign, "id = ?", campaign.ID)

	// Start immediately if requested
	if req.StartImmediately {
		if startErr := a.campaign.StartCampaign(c.Request.Context(), campaign.ID); startErr != nil {
			a.logger.Error("campaign created but failed to start immediately", zap.Error(startErr))
			// Return the campaign anyway; it was created successfully
			c.JSON(http.StatusCreated, gin.H{
				"data":        campaign,
				"card_count":  len(uniqueCardIDs),
				"start_error": startErr.Error(),
			})
			return
		}
		// Reload to reflect running status
		a.db.First(&campaign, "id = ?", campaign.ID)
	}

	c.JSON(http.StatusCreated, gin.H{
		"data":       campaign,
		"card_count": len(uniqueCardIDs),
	})
}

// GetCampaign handles GET /api/v1/campaigns/:id with stats.
func (a *API) GetCampaign(c *gin.Context) {
	id, ok := parseUUID(c, "id")
	if !ok {
		return
	}

	var campaign db.Campaign
	if err := a.db.
		Preload("CampaignCommands", func(tx *gorm.DB) *gorm.DB {
			return tx.Order("sequence ASC")
		}).
		Preload("CAPFile").
		Preload("Script").
		First(&campaign, "id = ?", id).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			errorResponse(c, http.StatusNotFound, "campaign not found")
			return
		}
		a.logger.Error("failed to get campaign", zap.Error(err))
		errorResponse(c, http.StatusInternalServerError, "failed to get campaign")
		return
	}

	// Compute campaign card stats
	type statusCount struct {
		Status string
		Count  int64
	}
	var counts []statusCount
	a.db.Model(&db.CampaignCard{}).
		Select("status, count(*) as count").
		Where("campaign_id = ?", id).
		Group("status").
		Scan(&counts)

	stats := map[string]int64{
		"total":       0,
		"pending":     0,
		"in_progress": 0,
		"completed":   0,
		"failed":      0,
		"skipped":     0,
	}
	for _, sc := range counts {
		stats[sc.Status] = sc.Count
		stats["total"] += sc.Count
	}

	c.JSON(http.StatusOK, gin.H{
		"data":  campaign,
		"stats": stats,
	})
}

// StartCampaign handles POST /api/v1/campaigns/:id/start.
func (a *API) StartCampaign(c *gin.Context) {
	id, ok := parseUUID(c, "id")
	if !ok {
		return
	}

	campaignID, _ := uuid.Parse(id)
	if err := a.campaign.StartCampaign(c.Request.Context(), campaignID); err != nil {
		a.logger.Error("failed to start campaign", zap.Error(err))
		errorResponse(c, http.StatusBadRequest, err.Error())
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "campaign started"})
}

// PauseCampaign handles POST /api/v1/campaigns/:id/pause.
func (a *API) PauseCampaign(c *gin.Context) {
	id, ok := parseUUID(c, "id")
	if !ok {
		return
	}

	campaignID, _ := uuid.Parse(id)
	if err := a.campaign.PauseCampaign(c.Request.Context(), campaignID); err != nil {
		a.logger.Error("failed to pause campaign", zap.Error(err))
		errorResponse(c, http.StatusBadRequest, err.Error())
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "campaign paused"})
}

// ResumeCampaign handles POST /api/v1/campaigns/:id/resume.
func (a *API) ResumeCampaign(c *gin.Context) {
	id, ok := parseUUID(c, "id")
	if !ok {
		return
	}

	campaignID, _ := uuid.Parse(id)
	if err := a.campaign.ResumeCampaign(c.Request.Context(), campaignID); err != nil {
		a.logger.Error("failed to resume campaign", zap.Error(err))
		errorResponse(c, http.StatusBadRequest, err.Error())
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "campaign resumed"})
}

// AbortCampaign handles POST /api/v1/campaigns/:id/abort.
func (a *API) AbortCampaign(c *gin.Context) {
	id, ok := parseUUID(c, "id")
	if !ok {
		return
	}

	campaignID, _ := uuid.Parse(id)
	if err := a.campaign.AbortCampaign(c.Request.Context(), campaignID); err != nil {
		a.logger.Error("failed to abort campaign", zap.Error(err))
		errorResponse(c, http.StatusBadRequest, err.Error())
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "campaign aborted"})
}

// RetryFailedCards handles POST /api/v1/campaigns/:id/retry-failed.
func (a *API) RetryFailedCards(c *gin.Context) {
	id, ok := parseUUID(c, "id")
	if !ok {
		return
	}

	campaignID, err := uuid.Parse(id)
	if err != nil {
		errorResponse(c, http.StatusBadRequest, "invalid campaign id")
		return
	}

	// Verify campaign exists
	var campaign db.Campaign
	if err := a.db.First(&campaign, "id = ?", campaignID).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			errorResponse(c, http.StatusNotFound, "campaign not found")
			return
		}
		a.logger.Error("failed to get campaign", zap.Error(err))
		errorResponse(c, http.StatusInternalServerError, "failed to get campaign")
		return
	}

	// Find the first command sequence to reset cards to
	var firstCmd db.CampaignCommand
	if err := a.db.Where("campaign_id = ?", campaignID).Order("sequence ASC").First(&firstCmd).Error; err != nil {
		a.logger.Error("failed to find first command", zap.Error(err))
		errorResponse(c, http.StatusInternalServerError, "failed to find campaign commands")
		return
	}

	// Reset all failed cards to pending
	result := a.db.Model(&db.CampaignCard{}).
		Where("campaign_id = ? AND status = ?", campaignID, "failed").
		Updates(map[string]interface{}{
			"status":       "pending",
			"retry_count":  0,
			"last_error":   nil,
			"current_step": firstCmd.Sequence,
			"updated_at":   time.Now(),
		})

	if result.Error != nil {
		a.logger.Error("failed to reset failed cards", zap.Error(result.Error))
		errorResponse(c, http.StatusInternalServerError, "failed to reset failed cards")
		return
	}

	// If campaign was completed/failed, set it back to pending so it can be restarted
	if campaign.Status == "completed" || campaign.Status == "completed_with_errors" || campaign.Status == "failed" {
		a.db.Model(&campaign).Updates(map[string]interface{}{
			"status":       "pending",
			"completed_at": nil,
		})
	}

	c.JSON(http.StatusOK, gin.H{
		"message":     "failed cards reset to pending",
		"cards_reset": result.RowsAffected,
	})
}
