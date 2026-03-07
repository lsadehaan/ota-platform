package otamanager

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"ota-platform/internal/db"
	kafkapkg "ota-platform/internal/kafka"
	"ota-platform/pkg/gsm0348"
	"ota-platform/pkg/hexutil"
	"ota-platform/pkg/smsframe"
)

// CampaignService orchestrates campaign execution: building OTA commands, sending
// them via Kafka, and processing delivery reports and mobile-originated responses.
type CampaignService struct {
	db       *gorm.DB
	producer *kafkapkg.Producer
	wsHub    *WSHub
	logger   *zap.Logger
}

// NewCampaignService creates a new CampaignService.
func NewCampaignService(database *gorm.DB, producer *kafkapkg.Producer, wsHub *WSHub, logger *zap.Logger) *CampaignService {
	return &CampaignService{
		db:       database,
		producer: producer,
		wsHub:    wsHub,
		logger:   logger,
	}
}

// StartCampaign transitions a campaign from pending to running and begins processing cards.
func (cs *CampaignService) StartCampaign(ctx context.Context, campaignID uuid.UUID) error {
	var campaign db.Campaign
	err := cs.db.WithContext(ctx).
		Preload("CampaignCommands", func(tx *gorm.DB) *gorm.DB {
			return tx.Order("sequence ASC")
		}).
		Preload("CampaignCommands.Application").
		Preload("CampaignCards").
		Preload("CampaignCards.Card").
		First(&campaign, "id = ?", campaignID).Error
	if err != nil {
		return fmt.Errorf("load campaign %s: %w", campaignID, err)
	}

	if campaign.Status != "pending" {
		return fmt.Errorf("campaign %s is in status %q, expected 'pending'", campaignID, campaign.Status)
	}

	if len(campaign.CampaignCommands) == 0 {
		return fmt.Errorf("campaign %s has no commands", campaignID)
	}

	now := time.Now()
	campaign.Status = "running"
	campaign.StartedAt = &now
	if err := cs.db.WithContext(ctx).Save(&campaign).Error; err != nil {
		return fmt.Errorf("update campaign status: %w", err)
	}

	cs.wsHub.Broadcast(&WSEvent{
		Type:       "campaign_progress",
		CampaignID: campaignID.String(),
		Data: map[string]interface{}{
			"status":     "running",
			"started_at": now,
		},
	})

	for i := range campaign.CampaignCards {
		cc := &campaign.CampaignCards[i]
		if cc.Status != "pending" {
			continue
		}
		if err := cs.processCardStep(ctx, &campaign, &cc.Card, cc); err != nil {
			cs.logger.Error("failed to process card step",
				zap.String("campaign_id", campaignID.String()),
				zap.String("card_id", cc.CardID.String()),
				zap.Error(err),
			)
			errMsg := err.Error()
			cc.Status = "failed"
			cc.LastError = &errMsg
			cs.db.WithContext(ctx).Save(cc)
		}
	}

	return nil
}

// PauseCampaign pauses a running campaign.
func (cs *CampaignService) PauseCampaign(ctx context.Context, campaignID uuid.UUID) error {
	result := cs.db.WithContext(ctx).
		Model(&db.Campaign{}).
		Where("id = ? AND status = ?", campaignID, "running").
		Update("status", "paused")
	if result.Error != nil {
		return fmt.Errorf("pause campaign: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return fmt.Errorf("campaign %s is not in 'running' status", campaignID)
	}

	cs.wsHub.Broadcast(&WSEvent{
		Type:       "campaign_progress",
		CampaignID: campaignID.String(),
		Data:       map[string]interface{}{"status": "paused"},
	})

	return nil
}

// ResumeCampaign resumes a paused campaign.
func (cs *CampaignService) ResumeCampaign(ctx context.Context, campaignID uuid.UUID) error {
	var campaign db.Campaign
	err := cs.db.WithContext(ctx).
		Preload("CampaignCommands", func(tx *gorm.DB) *gorm.DB {
			return tx.Order("sequence ASC")
		}).
		Preload("CampaignCommands.Application").
		Preload("CampaignCards").
		Preload("CampaignCards.Card").
		First(&campaign, "id = ? AND status = ?", campaignID, "paused").Error
	if err != nil {
		return fmt.Errorf("load paused campaign %s: %w", campaignID, err)
	}

	campaign.Status = "running"
	if err := cs.db.WithContext(ctx).Save(&campaign).Error; err != nil {
		return fmt.Errorf("update campaign status: %w", err)
	}

	cs.wsHub.Broadcast(&WSEvent{
		Type:       "campaign_progress",
		CampaignID: campaignID.String(),
		Data:       map[string]interface{}{"status": "running"},
	})

	// Resume processing for cards that are still pending or in_progress
	for i := range campaign.CampaignCards {
		cc := &campaign.CampaignCards[i]
		if cc.Status == "pending" {
			if err := cs.processCardStep(ctx, &campaign, &cc.Card, cc); err != nil {
				cs.logger.Error("failed to process card step on resume",
					zap.String("campaign_id", campaignID.String()),
					zap.String("card_id", cc.CardID.String()),
					zap.Error(err),
				)
				errMsg := err.Error()
				cc.Status = "failed"
				cc.LastError = &errMsg
				cs.db.WithContext(ctx).Save(cc)
			}
		}
	}

	return nil
}

// AbortCampaign stops a campaign and marks remaining cards as skipped.
func (cs *CampaignService) AbortCampaign(ctx context.Context, campaignID uuid.UUID) error {
	var campaign db.Campaign
	err := cs.db.WithContext(ctx).First(&campaign, "id = ?", campaignID).Error
	if err != nil {
		return fmt.Errorf("load campaign %s: %w", campaignID, err)
	}

	if campaign.Status != "running" && campaign.Status != "paused" {
		return fmt.Errorf("campaign %s is in status %q, cannot abort", campaignID, campaign.Status)
	}

	now := time.Now()
	campaign.Status = "aborted"
	campaign.CompletedAt = &now
	if err := cs.db.WithContext(ctx).Save(&campaign).Error; err != nil {
		return fmt.Errorf("update campaign status: %w", err)
	}

	// Mark all non-terminal cards as skipped
	cs.db.WithContext(ctx).
		Model(&db.CampaignCard{}).
		Where("campaign_id = ? AND status IN ?", campaignID, []string{"pending", "in_progress"}).
		Updates(map[string]interface{}{
			"status":     "skipped",
			"updated_at": now,
		})

	cs.wsHub.Broadcast(&WSEvent{
		Type:       "campaign_progress",
		CampaignID: campaignID.String(),
		Data: map[string]interface{}{
			"status":       "aborted",
			"completed_at": now,
		},
	})

	return nil
}

// processCardStep builds and sends the next command for a card in a campaign.
func (cs *CampaignService) processCardStep(ctx context.Context, campaign *db.Campaign, card *db.Card, campaignCard *db.CampaignCard) error {
	// 1. Find the current command by matching campaignCard.CurrentStep to command sequence.
	var currentCmd *db.CampaignCommand
	for i := range campaign.CampaignCommands {
		if campaign.CampaignCommands[i].Sequence == campaignCard.CurrentStep {
			currentCmd = &campaign.CampaignCommands[i]
			break
		}
	}
	if currentCmd == nil {
		return fmt.Errorf("no command found at sequence %d for campaign %s", campaignCard.CurrentStep, campaign.ID)
	}

	// 2. Load the application (TAR) for this command (already preloaded).
	app := &currentCmd.Application

	// 3. Build SecurityProfile from the application config.
	secProfile := buildSecurityProfile(app)

	// 4. Get/increment counter for this card+application.
	var cardCounter db.CardCounter
	err := cs.db.WithContext(ctx).
		Where("card_id = ? AND application_id = ?", card.ID, app.ID).
		FirstOrCreate(&cardCounter, db.CardCounter{
			CardID:        card.ID,
			ApplicationID: app.ID,
			CounterValue:  0,
		}).Error
	if err != nil {
		return fmt.Errorf("get card counter: %w", err)
	}

	counterValue := cardCounter.CounterValue
	cardCounter.CounterValue++
	if err := cs.db.WithContext(ctx).Save(&cardCounter).Error; err != nil {
		return fmt.Errorf("increment card counter: %w", err)
	}

	// 5. Build CommandPacketInput.
	var tar [3]byte
	copy(tar[:], app.TAR)

	var counter [5]byte
	binary.BigEndian.PutUint32(counter[1:], uint32(counterValue))
	counter[0] = byte(counterValue >> 32)

	input := &gsm0348.CommandPacketInput{
		TAR:          tar,
		Counter:      counter,
		CipheringKey: card.EncKey,
		SigningKey:    card.AuthKey,
		UserData:     currentCmd.Script,
	}

	// 6. Build the GSM 03.48 command packet.
	packet, err := secProfile.BuildCommandPacket(input)
	if err != nil {
		return fmt.Errorf("build command packet: %w", err)
	}

	// 7. Frame with SplitForConcat.
	var profile db.Profile
	if err := cs.db.WithContext(ctx).First(&profile, "id = ?", card.ProfileID).Error; err != nil {
		return fmt.Errorf("load card profile: %w", err)
	}

	bufferSize := profile.BufferSize
	maxConcat := profile.MaxConcatSMS
	if campaign.MaxConcatOverride != nil {
		maxConcat = *campaign.MaxConcatOverride
	}

	parts, err := smsframe.SplitForConcat(packet, bufferSize, maxConcat)
	if err != nil {
		return fmt.Errorf("split for concat: %w", err)
	}

	// 8. Create MessageLog entry.
	msgID := uuid.New()
	msgLog := db.MessageLog{
		ID:             msgID,
		CampaignID:     &campaign.ID,
		CardID:         card.ID,
		Direction:      "MT",
		RawPayload:     currentCmd.Script,
		SecuredPayload: packet,
		Status:         "sending",
	}
	if err := cs.db.WithContext(ctx).Create(&msgLog).Error; err != nil {
		return fmt.Errorf("create message log: %w", err)
	}

	// 9. Build SendSMSMessage and publish to Kafka.
	smsParts := make([]kafkapkg.SMSPart, len(parts))
	for i, p := range parts {
		smsParts[i] = kafkapkg.SMSPart{
			Sequence: i + 1,
			Total:    len(parts),
			RefNum:   0, // Ref num is embedded in the framed UDH already
			Payload:  hex.EncodeToString(p),
		}
	}

	smsMsg := kafkapkg.SendSMSMessage{
		MsgID:      msgID.String(),
		CampaignID: campaign.ID.String(),
		CardID:     card.ID.String(),
		MSISDN:     card.MSISDN,
		TON:        1, // International
		NPI:        1, // ISDN/telephone
		DataCoding: byte(profile.DCS),
		ProtocolID: byte(profile.PID),
		ESMClass:   0x40, // UDHI indicator
		Parts:      smsParts,
	}

	if err := cs.producer.Publish(ctx, card.MSISDN, smsMsg); err != nil {
		// Update message log status to failed.
		cs.db.WithContext(ctx).Model(&msgLog).Update("status", "send_failed")
		return fmt.Errorf("publish SMS to kafka: %w", err)
	}

	// 10. Update campaignCard status and last_msg_id.
	campaignCard.Status = "in_progress"
	campaignCard.LastMsgID = &msgID
	campaignCard.UpdatedAt = time.Now()
	if err := cs.db.WithContext(ctx).Save(campaignCard).Error; err != nil {
		return fmt.Errorf("update campaign card: %w", err)
	}

	// Update message log to sent.
	cs.db.WithContext(ctx).Model(&msgLog).Update("status", "sent")

	// 11. Broadcast progress via WebSocket hub.
	cs.wsHub.BroadcastToCampaign(campaign.ID.String(), &WSEvent{
		Type:       "card_status",
		CampaignID: campaign.ID.String(),
		CardID:     card.ID.String(),
		Data: map[string]interface{}{
			"status":       "in_progress",
			"current_step": campaignCard.CurrentStep,
			"msg_id":       msgID.String(),
			"msisdn":       card.MSISDN,
		},
	})

	cs.logger.Info("sent OTA command",
		zap.String("campaign_id", campaign.ID.String()),
		zap.String("card_id", card.ID.String()),
		zap.String("msisdn", card.MSISDN),
		zap.Int("step", campaignCard.CurrentStep),
		zap.Int("parts", len(parts)),
		zap.String("msg_id", msgID.String()),
	)

	return nil
}

// ProcessDLR handles a delivery report for a campaign message.
func (cs *CampaignService) ProcessDLR(ctx context.Context, dlr *kafkapkg.DLRMessage) error {
	msgID, err := uuid.Parse(dlr.MsgID)
	if err != nil {
		return fmt.Errorf("parse DLR msg_id %q: %w", dlr.MsgID, err)
	}

	// Find message_log by msg_id.
	var msgLog db.MessageLog
	if err := cs.db.WithContext(ctx).First(&msgLog, "id = ?", msgID).Error; err != nil {
		return fmt.Errorf("find message log %s: %w", msgID, err)
	}

	// Update DLR status.
	msgLog.DLRStatus = &dlr.Status
	msgLog.SMPPMessageID = &dlr.SMPPMessageID
	if err := cs.db.WithContext(ctx).Save(&msgLog).Error; err != nil {
		return fmt.Errorf("update message log DLR: %w", err)
	}

	// If no campaign, nothing more to do.
	if msgLog.CampaignID == nil {
		return nil
	}

	campaignID := *msgLog.CampaignID
	cardID := msgLog.CardID

	// Check campaign status -- only process if running.
	var campaign db.Campaign
	if err := cs.db.WithContext(ctx).First(&campaign, "id = ?", campaignID).Error; err != nil {
		return fmt.Errorf("load campaign: %w", err)
	}
	if campaign.Status != "running" {
		cs.logger.Debug("ignoring DLR for non-running campaign",
			zap.String("campaign_id", campaignID.String()),
			zap.String("status", campaign.Status),
		)
		return nil
	}

	// Find the campaign card.
	var cc db.CampaignCard
	if err := cs.db.WithContext(ctx).
		Where("campaign_id = ? AND card_id = ?", campaignID, cardID).
		First(&cc).Error; err != nil {
		return fmt.Errorf("find campaign card: %w", err)
	}

	cs.wsHub.BroadcastToCampaign(campaignID.String(), &WSEvent{
		Type:       "dlr_update",
		CampaignID: campaignID.String(),
		CardID:     cardID.String(),
		Data: map[string]interface{}{
			"msg_id":     dlr.MsgID,
			"dlr_status": dlr.Status,
		},
	})

	switch dlr.Status {
	case "DELIVRD":
		// Check if this command expects a response (MO/PoR).
		var currentCmd db.CampaignCommand
		err := cs.db.WithContext(ctx).
			Where("campaign_id = ? AND sequence = ?", campaignID, cc.CurrentStep).
			First(&currentCmd).Error
		if err != nil {
			return fmt.Errorf("find current command: %w", err)
		}

		if currentCmd.ExpectResponse {
			// Wait for MO -- status stays in_progress.
			cs.logger.Debug("DLR delivered, awaiting MO response",
				zap.String("campaign_id", campaignID.String()),
				zap.String("card_id", cardID.String()),
			)
		} else {
			// No response expected -- advance to next step or complete.
			if err := cs.advanceCardStep(ctx, campaignID, cardID); err != nil {
				return fmt.Errorf("advance card step: %w", err)
			}
		}

	case "FAILED", "UNDELIV", "EXPIRED", "DELETED", "REJECTD":
		// Increment retry count.
		cc.RetryCount++
		errDesc := fmt.Sprintf("DLR status: %s (error_code: %d)", dlr.Status, dlr.ErrorCode)
		cc.LastError = &errDesc

		if cc.RetryCount < campaign.MaxRetries {
			// Retry: reload campaign with commands for processCardStep.
			cc.Status = "pending"
			cc.UpdatedAt = time.Now()
			if err := cs.db.WithContext(ctx).Save(&cc).Error; err != nil {
				return fmt.Errorf("save campaign card for retry: %w", err)
			}

			var fullCampaign db.Campaign
			if err := cs.db.WithContext(ctx).
				Preload("CampaignCommands", func(tx *gorm.DB) *gorm.DB {
					return tx.Order("sequence ASC")
				}).
				Preload("CampaignCommands.Application").
				First(&fullCampaign, "id = ?", campaignID).Error; err != nil {
				return fmt.Errorf("reload campaign for retry: %w", err)
			}

			var card db.Card
			if err := cs.db.WithContext(ctx).First(&card, "id = ?", cardID).Error; err != nil {
				return fmt.Errorf("load card for retry: %w", err)
			}

			cs.logger.Info("retrying card",
				zap.String("campaign_id", campaignID.String()),
				zap.String("card_id", cardID.String()),
				zap.Int("retry_count", cc.RetryCount),
			)

			if err := cs.processCardStep(ctx, &fullCampaign, &card, &cc); err != nil {
				failErr := err.Error()
				cc.Status = "failed"
				cc.LastError = &failErr
				cs.db.WithContext(ctx).Save(&cc)
				cs.checkCampaignCompletion(ctx, campaignID)
				return fmt.Errorf("retry process card step: %w", err)
			}
		} else {
			// Max retries exhausted, mark card as failed.
			cc.Status = "failed"
			cc.UpdatedAt = time.Now()
			if err := cs.db.WithContext(ctx).Save(&cc).Error; err != nil {
				return fmt.Errorf("save failed campaign card: %w", err)
			}

			cs.logger.Warn("card failed after max retries",
				zap.String("campaign_id", campaignID.String()),
				zap.String("card_id", cardID.String()),
				zap.Int("retries", cc.RetryCount),
			)

			cs.wsHub.BroadcastToCampaign(campaignID.String(), &WSEvent{
				Type:       "card_status",
				CampaignID: campaignID.String(),
				CardID:     cardID.String(),
				Data: map[string]interface{}{
					"status":      "failed",
					"last_error":  errDesc,
					"retry_count": cc.RetryCount,
				},
			})

			cs.checkCampaignCompletion(ctx, campaignID)
		}
	}

	return nil
}

// ProcessMO handles a mobile-originated response (PoR from SIM).
func (cs *CampaignService) ProcessMO(ctx context.Context, mo *kafkapkg.MOMessage) error {
	// Find card by source MSISDN.
	var card db.Card
	if err := cs.db.WithContext(ctx).Where("msisdn = ?", mo.SourceMSISDN).First(&card).Error; err != nil {
		return fmt.Errorf("find card by msisdn %s: %w", mo.SourceMSISDN, err)
	}

	// Find the most recent in_progress campaign_card for this card.
	var cc db.CampaignCard
	if err := cs.db.WithContext(ctx).
		Where("card_id = ? AND status = ?", card.ID, "in_progress").
		Order("updated_at DESC").
		First(&cc).Error; err != nil {
		return fmt.Errorf("find in_progress campaign card for card %s: %w", card.ID, err)
	}

	campaignID := cc.CampaignID

	// Load the current command to get the application (for security profile).
	var currentCmd db.CampaignCommand
	if err := cs.db.WithContext(ctx).
		Preload("Application").
		Where("campaign_id = ? AND sequence = ?", campaignID, cc.CurrentStep).
		First(&currentCmd).Error; err != nil {
		return fmt.Errorf("find current command: %w", err)
	}

	// Parse the MO payload.
	payloadBytes, err := hexutil.Decode(mo.PayloadHex)
	if err != nil {
		return fmt.Errorf("decode MO payload hex: %w", err)
	}

	// Build security profile and parse response.
	secProfile := buildSecurityProfile(&currentCmd.Application)
	resp, err := secProfile.ParseResponsePacket(payloadBytes, card.EncKey, card.AuthKey)
	if err != nil {
		return fmt.Errorf("parse response packet: %w", err)
	}

	// Update the message log with PoR data.
	if cc.LastMsgID != nil {
		porStatus := int16(resp.StatusCode)
		cs.db.WithContext(ctx).
			Model(&db.MessageLog{}).
			Where("id = ?", *cc.LastMsgID).
			Updates(map[string]interface{}{
				"por_status_code": porStatus,
				"por_data":        resp.Data,
				"status":          "processed",
			})
	}

	// Create an MO message log entry.
	moLog := db.MessageLog{
		ID:         uuid.New(),
		CampaignID: &campaignID,
		CardID:     card.ID,
		Direction:  "MO",
		RawPayload: payloadBytes,
		Status:     "received",
	}
	cs.db.WithContext(ctx).Create(&moLog)

	cs.logger.Info("received MO response",
		zap.String("campaign_id", campaignID.String()),
		zap.String("card_id", card.ID.String()),
		zap.String("msisdn", mo.SourceMSISDN),
		zap.Uint8("por_status", resp.StatusCode),
		zap.String("por_data", hex.EncodeToString(resp.Data)),
	)

	// Evaluate PoR status.
	if resp.StatusCode == gsm0348.RespOK {
		cs.wsHub.BroadcastToCampaign(campaignID.String(), &WSEvent{
			Type:       "card_status",
			CampaignID: campaignID.String(),
			CardID:     card.ID.String(),
			Data: map[string]interface{}{
				"por_status":   "ok",
				"current_step": cc.CurrentStep,
				"por_data":     hex.EncodeToString(resp.Data),
			},
		})

		if err := cs.advanceCardStep(ctx, campaignID, card.ID); err != nil {
			return fmt.Errorf("advance card step after MO: %w", err)
		}
	} else {
		// PoR error -- mark card as failed.
		errDesc := fmt.Sprintf("PoR error: status_code=0x%02X (%s)", resp.StatusCode, porStatusDescription(resp.StatusCode))
		cc.Status = "failed"
		cc.LastError = &errDesc
		cc.UpdatedAt = time.Now()
		if err := cs.db.WithContext(ctx).Save(&cc).Error; err != nil {
			return fmt.Errorf("save failed campaign card: %w", err)
		}

		cs.wsHub.BroadcastToCampaign(campaignID.String(), &WSEvent{
			Type:       "card_status",
			CampaignID: campaignID.String(),
			CardID:     card.ID.String(),
			Data: map[string]interface{}{
				"status":     "failed",
				"por_status": fmt.Sprintf("0x%02X", resp.StatusCode),
				"last_error": errDesc,
			},
		})

		cs.logger.Warn("card failed due to PoR error",
			zap.String("campaign_id", campaignID.String()),
			zap.String("card_id", card.ID.String()),
			zap.Uint8("status_code", resp.StatusCode),
		)

		cs.checkCampaignCompletion(ctx, campaignID)
	}

	return nil
}

// advanceCardStep moves a card to the next command step or marks as complete.
func (cs *CampaignService) advanceCardStep(ctx context.Context, campaignID, cardID uuid.UUID) error {
	var cc db.CampaignCard
	if err := cs.db.WithContext(ctx).
		Where("campaign_id = ? AND card_id = ?", campaignID, cardID).
		First(&cc).Error; err != nil {
		return fmt.Errorf("find campaign card: %w", err)
	}

	// Count total commands in campaign.
	var totalCommands int64
	cs.db.WithContext(ctx).
		Model(&db.CampaignCommand{}).
		Where("campaign_id = ?", campaignID).
		Count(&totalCommands)

	// Find the next sequence number.
	var nextCmd db.CampaignCommand
	err := cs.db.WithContext(ctx).
		Where("campaign_id = ? AND sequence > ?", campaignID, cc.CurrentStep).
		Order("sequence ASC").
		First(&nextCmd).Error

	if err != nil {
		// No more commands -- mark card as completed.
		cc.Status = "completed"
		cc.UpdatedAt = time.Now()
		if err := cs.db.WithContext(ctx).Save(&cc).Error; err != nil {
			return fmt.Errorf("save completed campaign card: %w", err)
		}

		cs.wsHub.BroadcastToCampaign(campaignID.String(), &WSEvent{
			Type:       "card_status",
			CampaignID: campaignID.String(),
			CardID:     cardID.String(),
			Data: map[string]interface{}{
				"status": "completed",
			},
		})

		cs.logger.Info("card completed all steps",
			zap.String("campaign_id", campaignID.String()),
			zap.String("card_id", cardID.String()),
		)

		return cs.checkCampaignCompletion(ctx, campaignID)
	}

	// Advance to next step.
	cc.CurrentStep = nextCmd.Sequence
	cc.Status = "pending"
	cc.RetryCount = 0
	cc.UpdatedAt = time.Now()
	if err := cs.db.WithContext(ctx).Save(&cc).Error; err != nil {
		return fmt.Errorf("save advanced campaign card: %w", err)
	}

	// Check campaign is still running before processing next step.
	var campaign db.Campaign
	if err := cs.db.WithContext(ctx).
		Preload("CampaignCommands", func(tx *gorm.DB) *gorm.DB {
			return tx.Order("sequence ASC")
		}).
		Preload("CampaignCommands.Application").
		First(&campaign, "id = ? AND status = ?", campaignID, "running").Error; err != nil {
		cs.logger.Debug("campaign no longer running, not advancing card",
			zap.String("campaign_id", campaignID.String()),
		)
		return nil
	}

	var card db.Card
	if err := cs.db.WithContext(ctx).First(&card, "id = ?", cardID).Error; err != nil {
		return fmt.Errorf("load card: %w", err)
	}

	return cs.processCardStep(ctx, &campaign, &card, &cc)
}

// checkCampaignCompletion checks if all cards are done and updates campaign status.
func (cs *CampaignService) checkCampaignCompletion(ctx context.Context, campaignID uuid.UUID) error {
	var pendingOrInProgress int64
	cs.db.WithContext(ctx).
		Model(&db.CampaignCard{}).
		Where("campaign_id = ? AND status IN ?", campaignID, []string{"pending", "in_progress"}).
		Count(&pendingOrInProgress)

	if pendingOrInProgress > 0 {
		// Still cards being processed.
		return nil
	}

	// All cards are in a terminal state. Determine final campaign status.
	var failedCount int64
	cs.db.WithContext(ctx).
		Model(&db.CampaignCard{}).
		Where("campaign_id = ? AND status = ?", campaignID, "failed").
		Count(&failedCount)

	var completedCount int64
	cs.db.WithContext(ctx).
		Model(&db.CampaignCard{}).
		Where("campaign_id = ? AND status = ?", campaignID, "completed").
		Count(&completedCount)

	now := time.Now()
	var finalStatus string
	if failedCount > 0 && completedCount == 0 {
		finalStatus = "failed"
	} else if failedCount > 0 {
		finalStatus = "completed_with_errors"
	} else {
		finalStatus = "completed"
	}

	cs.db.WithContext(ctx).
		Model(&db.Campaign{}).
		Where("id = ?", campaignID).
		Updates(map[string]interface{}{
			"status":       finalStatus,
			"completed_at": now,
		})

	cs.wsHub.Broadcast(&WSEvent{
		Type:       "campaign_progress",
		CampaignID: campaignID.String(),
		Data: map[string]interface{}{
			"status":       finalStatus,
			"completed_at": now,
			"completed":    completedCount,
			"failed":       failedCount,
		},
	})

	cs.logger.Info("campaign completed",
		zap.String("campaign_id", campaignID.String()),
		zap.String("final_status", finalStatus),
		zap.Int64("completed_cards", completedCount),
		zap.Int64("failed_cards", failedCount),
	)

	return nil
}

// buildSecurityProfile converts a db.Application to a gsm0348.SecurityProfile.
func buildSecurityProfile(app *db.Application) *gsm0348.SecurityProfile {
	return &gsm0348.SecurityProfile{
		CertMode:    parseCertificationMode(app.CertificationMode),
		Ciphered:    app.Ciphered,
		CounterMode: parseCounterMode(app.CounterMode),
		PoRMode:     parsePoRMode(app.PORMode),
		PoRCertMode: parseCertificationMode(app.PORCertMode),
		PoRCiphered: app.PORCiphered,
		PoRProtocol: parsePoRProtocol(app.PORProtocol),

		KIcAlgo:     parseAlgo(app.KIcAlgo),
		KIcMode:     parseCipherMode(app.KIcMode),
		KIcKeysetID: byte(app.KIcKeysetID),

		KIDAlgo:     parseAlgo(app.KIdAlgo),
		KIDMode:     parseCipherMode(app.KIdMode),
		KIDKeysetID: byte(app.KIdKeysetID),

		SecurityBytesWithLengthsAndUDHL: true,
	}
}

// parseCertificationMode converts a string certification mode to the gsm0348 constant.
func parseCertificationMode(mode string) gsm0348.CertificationMode {
	switch mode {
	case "NO_SECURITY", "NONE":
		return gsm0348.CertNone
	case "RC":
		return gsm0348.CertRC
	case "CC":
		return gsm0348.CertCC
	case "DS":
		return gsm0348.CertDS
	default:
		return gsm0348.CertNone
	}
}

// parseCounterMode converts a string counter mode to the gsm0348 constant.
func parseCounterMode(mode string) gsm0348.CounterMode {
	switch mode {
	case "NO_COUNTER", "NONE":
		return gsm0348.CounterNone
	case "COUNTER_NO_REPLAY":
		return gsm0348.CounterNoReplay
	case "COUNTER_REPLAY_OR_CHECK":
		return gsm0348.CounterReplayCheck
	default:
		return gsm0348.CounterNone
	}
}

// parsePoRMode converts a string PoR mode to the gsm0348 constant.
func parsePoRMode(mode string) gsm0348.PoRMode {
	switch mode {
	case "NO_REPLY", "NONE":
		return gsm0348.PoRNone
	case "REPLY_ALWAYS":
		return gsm0348.PoRAlways
	case "REPLY_ON_ERROR":
		return gsm0348.PoROnError
	default:
		return gsm0348.PoRNone
	}
}

// parseCipherMode converts a string cipher mode to the gsm0348 constant.
func parseCipherMode(mode string) gsm0348.CipherMode {
	switch mode {
	case "DES_CBC":
		return gsm0348.CipherDES_CBC
	case "TRIPLE_DES_CBC_2_KEYS":
		return gsm0348.Cipher3DES_CBC_2Keys
	case "TRIPLE_DES_CBC_3_KEYS":
		return gsm0348.Cipher3DES_CBC_3Keys
	case "AES_CBC":
		return gsm0348.CipherAES_CBC
	default:
		return gsm0348.CipherDES_CBC
	}
}

// parseAlgo converts a string algorithm identifier to a byte value.
func parseAlgo(algo string) byte {
	switch algo {
	case "DES":
		return 0x01
	case "AES":
		return 0x02
	default:
		return 0x01
	}
}

// parsePoRProtocol converts a string PoR protocol to a byte value.
func parsePoRProtocol(protocol string) byte {
	switch protocol {
	case "SMS_DELIVER_REPORT":
		return 0x01
	case "SMS_SUBMIT":
		return 0x02
	default:
		return 0x02
	}
}

// porStatusDescription returns a human-readable description of a GSM 03.48 PoR status code.
func porStatusDescription(code byte) string {
	switch code {
	case gsm0348.RespOK:
		return "command executed successfully"
	case gsm0348.RespRCCCDSFailed:
		return "RC/CC/DS verification failed"
	case gsm0348.RespCNTRLow:
		return "counter too low"
	case gsm0348.RespCNTRHighNoUpdate:
		return "counter too high, not updated"
	case gsm0348.RespCNTRHighUpdated:
		return "counter too high, updated"
	case gsm0348.RespCNTRBlocked:
		return "counter blocked"
	case gsm0348.RespCryptError:
		return "cryptographic error"
	case gsm0348.RespInsNotSupported:
		return "instruction not supported"
	case gsm0348.RespCNTRIncreaseNotAllowed:
		return "counter increase not allowed"
	case gsm0348.RespTARUnknown:
		return "TAR unknown"
	case gsm0348.RespInsufficientMemory:
		return "insufficient memory"
	default:
		return "unknown status"
	}
}
