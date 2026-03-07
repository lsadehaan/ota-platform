package otamanager

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"ota-platform/internal/db"
	kafkapkg "ota-platform/internal/kafka"
	redispkg "ota-platform/internal/redis"
	"ota-platform/pkg/gsm0348"
)

// CampaignService orchestrates campaign lifecycle: starting, pausing, resuming,
// and aborting campaigns. Card-level processing (OTA command building, DLR/MO
// handling) is delegated to CardWorker via the transactional outbox pattern.
type CampaignService struct {
	db     *gorm.DB
	redis  *redispkg.Client
	wsHub  *WSHub
	logger *zap.Logger
}

// NewCampaignService creates a new CampaignService.
func NewCampaignService(database *gorm.DB, rdb *redispkg.Client, wsHub *WSHub, logger *zap.Logger) *CampaignService {
	return &CampaignService{
		db:     database,
		redis:  rdb,
		wsHub:  wsHub,
		logger: logger,
	}
}

// StartCampaign transitions a campaign from pending to running. Instead of
// processing cards sequentially, it writes card.activate events to the outbox
// table in the same DB transaction as the status update. The OutboxPublisher
// picks them up and publishes to Kafka, where CardWorker processes each card.
func (cs *CampaignService) StartCampaign(ctx context.Context, campaignID uuid.UUID) error {
	// 1. Load campaign with commands and cards (for validation + outbox writes)
	var campaign db.Campaign
	err := cs.db.WithContext(ctx).
		Preload("CampaignCommands", func(tx *gorm.DB) *gorm.DB { return tx.Order("sequence ASC") }).
		Preload("CampaignCommands.Application").
		Preload("CampaignCards").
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
	firstStep := campaign.CampaignCommands[0].Sequence

	// 2. Cache campaign commands in Redis for workers
	cacheCommands := make([]redispkg.CampaignCommandCache, len(campaign.CampaignCommands))
	for i, cmd := range campaign.CampaignCommands {
		app := cmd.Application
		cacheCommands[i] = redispkg.CampaignCommandCache{
			Sequence:       cmd.Sequence,
			ApplicationID:  cmd.ApplicationID.String(),
			Script:         cmd.Script,
			ExpectResponse: cmd.ExpectResponse,
			TAR:            app.TAR,
			KIcAlgo:        app.KIcAlgo,
			KIcMode:        app.KIcMode,
			KIcKeysetID:    int(app.KIcKeysetID),
			KIdAlgo:        app.KIdAlgo,
			KIdMode:        app.KIdMode,
			KIdKeysetID:    int(app.KIdKeysetID),
			CertMode:       app.CertificationMode,
			Ciphered:       app.Ciphered,
			CounterMode:    app.CounterMode,
			PORMode:        app.PORMode,
			PORProtocol:    app.PORProtocol,
			PORCiphered:    app.PORCiphered,
			PORCertMode:    app.PORCertMode,
		}
	}
	if cs.redis != nil {
		if err := cs.redis.CacheCampaignCommands(ctx, campaignID.String(), cacheCommands); err != nil {
			cs.logger.Warn("failed to cache campaign commands in Redis", zap.Error(err))
		}
	}

	// 3. Transactional outbox: update campaign + cards + write outbox rows
	var pendingCards int
	err = cs.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Update campaign status
		if err := tx.Model(&campaign).Updates(map[string]interface{}{
			"status": "running", "started_at": now,
		}).Error; err != nil {
			return err
		}

		// Batch-update pending cards to activating
		tx.Model(&db.CampaignCard{}).
			Where("campaign_id = ? AND status = ?", campaignID, "pending").
			Update("status", "activating")

		// Create outbox rows for each pending card
		for _, cc := range campaign.CampaignCards {
			if cc.Status != "pending" {
				continue
			}
			pendingCards++

			event := kafkapkg.CardEvent{
				Type:       "card.activate",
				EventID:    uuid.New().String(),
				CardID:     cc.CardID.String(),
				CampaignID: campaignID.String(),
				Step:       firstStep,
				Timestamp:  now,
			}
			payload, _ := json.Marshal(event)

			outboxRow := db.Outbox{
				ID:      uuid.New(),
				Topic:   "card-events",
				Key:     cc.CardID.String(),
				Payload: payload,
			}
			if err := tx.Create(&outboxRow).Error; err != nil {
				return fmt.Errorf("create outbox row for card %s: %w", cc.CardID, err)
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("start campaign transaction: %w", err)
	}

	// 4. Initialize progress in Redis
	if cs.redis != nil {
		if err := cs.redis.SetCampaignStatus(ctx, campaignID.String(), "running"); err != nil {
			cs.logger.Warn("failed to set campaign status in Redis", zap.Error(err))
		}
		if err := cs.redis.InitProgress(ctx, campaignID.String(), int64(pendingCards)); err != nil {
			cs.logger.Warn("failed to init progress in Redis", zap.Error(err))
		}
	}

	// 5. WebSocket broadcast
	cs.wsHub.Broadcast(&WSEvent{
		Type:       "campaign_progress",
		CampaignID: campaignID.String(),
		Data: map[string]interface{}{
			"status": "running", "started_at": now, "total_cards": pendingCards,
		},
	})

	cs.logger.Info("campaign started (async)",
		zap.String("campaign_id", campaignID.String()),
		zap.Int("pending_cards", pendingCards),
	)
	return nil
}

// PauseCampaign pauses a running campaign.
func (cs *CampaignService) PauseCampaign(ctx context.Context, campaignID uuid.UUID) error {
	result := cs.db.WithContext(ctx).Model(&db.Campaign{}).
		Where("id = ? AND status = ?", campaignID, "running").
		Update("status", "paused")
	if result.Error != nil {
		return fmt.Errorf("pause campaign: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return fmt.Errorf("campaign %s is not in 'running' status", campaignID)
	}
	if cs.redis != nil {
		cs.redis.SetCampaignStatus(ctx, campaignID.String(), "paused")
	}
	cs.wsHub.Broadcast(&WSEvent{
		Type: "campaign_progress", CampaignID: campaignID.String(),
		Data: map[string]interface{}{"status": "paused"},
	})
	return nil
}

// ResumeCampaign resumes a paused campaign. Like StartCampaign, it uses the
// transactional outbox pattern to enqueue card.activate events for cards that
// are still pending or in an activating state.
func (cs *CampaignService) ResumeCampaign(ctx context.Context, campaignID uuid.UUID) error {
	var campaign db.Campaign
	err := cs.db.WithContext(ctx).
		Preload("CampaignCommands", func(tx *gorm.DB) *gorm.DB { return tx.Order("sequence ASC") }).
		Preload("CampaignCommands.Application").
		Preload("CampaignCards").
		First(&campaign, "id = ? AND status = ?", campaignID, "paused").Error
	if err != nil {
		return fmt.Errorf("load paused campaign %s: %w", campaignID, err)
	}

	if len(campaign.CampaignCommands) == 0 {
		return fmt.Errorf("campaign %s has no commands", campaignID)
	}

	now := time.Now()

	// Cache campaign commands in Redis for workers
	cacheCommands := make([]redispkg.CampaignCommandCache, len(campaign.CampaignCommands))
	for i, cmd := range campaign.CampaignCommands {
		app := cmd.Application
		cacheCommands[i] = redispkg.CampaignCommandCache{
			Sequence:       cmd.Sequence,
			ApplicationID:  cmd.ApplicationID.String(),
			Script:         cmd.Script,
			ExpectResponse: cmd.ExpectResponse,
			TAR:            app.TAR,
			KIcAlgo:        app.KIcAlgo,
			KIcMode:        app.KIcMode,
			KIcKeysetID:    int(app.KIcKeysetID),
			KIdAlgo:        app.KIdAlgo,
			KIdMode:        app.KIdMode,
			KIdKeysetID:    int(app.KIdKeysetID),
			CertMode:       app.CertificationMode,
			Ciphered:       app.Ciphered,
			CounterMode:    app.CounterMode,
			PORMode:        app.PORMode,
			PORProtocol:    app.PORProtocol,
			PORCiphered:    app.PORCiphered,
			PORCertMode:    app.PORCertMode,
		}
	}
	if cs.redis != nil {
		if err := cs.redis.CacheCampaignCommands(ctx, campaignID.String(), cacheCommands); err != nil {
			cs.logger.Warn("failed to cache campaign commands in Redis on resume", zap.Error(err))
		}
	}

	// Transactional outbox: update campaign + write outbox rows for resumable cards
	var pendingCards int
	err = cs.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Update campaign status
		if err := tx.Model(&campaign).Update("status", "running").Error; err != nil {
			return err
		}

		// Create outbox rows for cards that need to be (re)activated
		for _, cc := range campaign.CampaignCards {
			if cc.Status != "pending" && cc.Status != "activating" {
				continue
			}
			pendingCards++

			// Use the card's current step (may have advanced before pause)
			step := cc.CurrentStep
			if step == 0 {
				step = campaign.CampaignCommands[0].Sequence
			}

			// Batch-update to activating
			tx.Model(&db.CampaignCard{}).
				Where("campaign_id = ? AND card_id = ? AND status IN ?", campaignID, cc.CardID, []string{"pending", "activating"}).
				Update("status", "activating")

			event := kafkapkg.CardEvent{
				Type:       "card.activate",
				EventID:    uuid.New().String(),
				CardID:     cc.CardID.String(),
				CampaignID: campaignID.String(),
				Step:       step,
				RetryCount: cc.RetryCount,
				Timestamp:  now,
			}
			payload, _ := json.Marshal(event)

			outboxRow := db.Outbox{
				ID:      uuid.New(),
				Topic:   "card-events",
				Key:     cc.CardID.String(),
				Payload: payload,
			}
			if err := tx.Create(&outboxRow).Error; err != nil {
				return fmt.Errorf("create outbox row for card %s: %w", cc.CardID, err)
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("resume campaign transaction: %w", err)
	}

	// Update Redis
	if cs.redis != nil {
		if err := cs.redis.SetCampaignStatus(ctx, campaignID.String(), "running"); err != nil {
			cs.logger.Warn("failed to set campaign status in Redis", zap.Error(err))
		}
	}

	cs.wsHub.Broadcast(&WSEvent{
		Type:       "campaign_progress",
		CampaignID: campaignID.String(),
		Data: map[string]interface{}{
			"status":        "running",
			"resumed_cards": pendingCards,
		},
	})

	cs.logger.Info("campaign resumed (async)",
		zap.String("campaign_id", campaignID.String()),
		zap.Int("pending_cards", pendingCards),
	)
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
		Where("campaign_id = ? AND status IN ?", campaignID, []string{"pending", "activating", "in_progress"}).
		Updates(map[string]interface{}{
			"status":     "skipped",
			"updated_at": now,
		})

	// Update Redis
	if cs.redis != nil {
		cs.redis.SetCampaignStatus(ctx, campaignID.String(), "aborted")
	}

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

// ---------------------------------------------------------------------------
// Helper functions (used by card_worker.go)
// ---------------------------------------------------------------------------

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
