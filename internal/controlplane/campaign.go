package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"ota-platform/internal/db"
	"ota-platform/internal/execstate"
	"ota-platform/internal/pipeline"
	"ota-platform/internal/store"
)

const (
	schedulerInterval = 5 * time.Second
)

// Card statuses the control plane reactivates, and the campaign statuses its
// actions start from.
var (
	statusesToActivate = []string{"pending", "queued"}
	startableStatuses  = []string{"draft", "scheduled"}
	abortableStatuses  = []string{"draft", "scheduled", "running", "paused"}
)

// CampaignService runs the campaign lifecycle: start, pause, resume, abort,
// retry and scheduled starts. Card-level work is done by the planner and
// executor from the shards it writes; completion is set by the engine.
type CampaignService struct {
	db    *gorm.DB
	coord CoordinationStore
	query QueryStore
	wsHub *WSHub
	// shardSize: cards per planner shard (CAMPAIGN_SHARD_SIZE).
	shardSize int
	logger    *zap.Logger
}

// NewCampaignService creates a new CampaignService.
func NewCampaignService(database *gorm.DB, coord CoordinationStore, queryStore QueryStore, wsHub *WSHub, shardSize int, logger *zap.Logger) *CampaignService {
	return &CampaignService{db: database, coord: coord, query: queryStore, wsHub: wsHub, shardSize: shardSize, logger: logger}
}

// lockCampaign loads the campaign row FOR UPDATE.
func lockCampaign(ctx context.Context, tx *gorm.DB, id uuid.UUID) (db.Campaign, error) {
	var camp db.Campaign
	err := tx.WithContext(ctx).Clauses(clause.Locking{Strength: "UPDATE"}).First(&camp, "id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return camp, errNotFound("No campaign with this ID.")
	}
	return camp, err
}

// loadCommands returns the campaign's commands with their applications, by sequence.
func loadCommands(ctx context.Context, tx *gorm.DB, id uuid.UUID) ([]db.CampaignCommand, error) {
	var cmds []db.CampaignCommand
	err := tx.WithContext(ctx).Preload("Application").Where("campaign_id = ?", id).Order("sequence").Find(&cmds).Error
	return cmds, err
}

func setStatus(ctx context.Context, tx *gorm.DB, id uuid.UUID, updates map[string]any) error {
	updates["updated_at"] = time.Now()
	return tx.WithContext(ctx).Model(&db.Campaign{}).Where("id = ?", id).Updates(updates).Error
}

func (cs *CampaignService) cacheCommands(ctx context.Context, id uuid.UUID, cmds []db.CampaignCommand) {
	if cs.coord == nil {
		return
	}
	cache := make([]execstate.CampaignCommandCache, len(cmds))
	for i, cmd := range cmds {
		app := cmd.Application
		cache[i] = execstate.CampaignCommandCache{
			Sequence: cmd.Sequence, ApplicationID: cmd.ApplicationID.String(), Script: cmd.Script,
			ExpectResponse: cmd.ExpectResponse, TAR: app.TAR,
			KIcAlgo: app.KIcAlgo, KIcMode: app.KIcMode,
			KIdAlgo: app.KIdAlgo, KIdMode: app.KIdMode,
			CertMode: app.CertificationMode, Ciphered: app.Ciphered, CounterMode: app.CounterMode,
			PORMode: app.PORMode, PORProtocol: app.PORProtocol, PORCiphered: app.PORCiphered, PORCertMode: app.PORCertMode,
		}
	}
	if err := cs.coord.CacheCampaignCommands(ctx, id.String(), cache); err != nil {
		cs.logger.Warn("cache campaign commands", zap.String("campaign_id", id.String()), zap.Error(err))
	}
}

// announce publishes the new status to the coordination store and WebSocket.
func (cs *CampaignService) announce(ctx context.Context, id uuid.UUID, status string) {
	if cs.coord != nil {
		if err := cs.coord.SetCampaignStatus(ctx, id.String(), status); err != nil {
			cs.logger.Warn("set campaign status in coordination store", zap.Error(err))
		}
	}
	if cs.wsHub != nil {
		cs.wsHub.Broadcast(&WSEvent{Type: "campaign_status", CampaignID: id.String(), Data: map[string]any{"status": status}})
	}
}

func activation(campaignID uuid.UUID, cardID uuid.UUID, step, retryCount int, now time.Time) pipeline.CardEvent {
	return pipeline.CardEvent{
		Type: "card.activate", EventID: uuid.New().String(), CardID: cardID.String(), CampaignID: campaignID.String(),
		Step: step, RetryCount: retryCount, Timestamp: now,
	}
}

// createShards appends planner shards for events after the campaign's last shard.
func (cs *CampaignService) createShards(ctx context.Context, tx *gorm.DB, campaignID uuid.UUID, events []pipeline.CardEvent) error {
	if len(events) == 0 {
		return nil
	}
	var last int
	if err := tx.WithContext(ctx).Model(&db.CampaignShard{}).Where("campaign_id = ?", campaignID).
		Select("COALESCE(MAX(sequence), 0)").Scan(&last).Error; err != nil {
		return fmt.Errorf("last shard sequence: %w", err)
	}
	size := cs.shardSize
	for i := 0; i < len(events); i += size {
		chunk := events[i:min(i+size, len(events))]
		items, err := json.Marshal(chunk)
		if err != nil {
			return err
		}
		last++
		shard := db.CampaignShard{ID: uuid.New(), CampaignID: campaignID, Sequence: last, Status: "pending", ItemCount: len(chunk), Items: items}
		if err := tx.WithContext(ctx).Omit("Campaign").Create(&shard).Error; err != nil {
			return fmt.Errorf("create campaign shard: %w", err)
		}
	}
	return nil
}

// StartCampaign moves a draft or scheduled campaign to running: it writes the
// first card states and the planner shards in one transaction.
func (cs *CampaignService) StartCampaign(ctx context.Context, id uuid.UUID) error {
	now := time.Now()
	var cmds []db.CampaignCommand
	var cards int64
	err := cs.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		camp, err := lockCampaign(ctx, tx, id)
		if err != nil {
			return err
		}
		if !slices.Contains(startableStatuses, camp.Status) {
			return errConflict("The campaign is %s; only a draft or scheduled campaign can start.", camp.Status)
		}
		settings, err := loadSettings(ctx, tx)
		if err != nil {
			return err
		}
		if camp.ApprovedAt == nil && approvalRequired(settings.StartApproval, camp.CampaignType, camp.TemplateID) {
			return errConflict("The campaign needs the approval of a second person before it starts.")
		}
		if cmds, err = loadCommands(ctx, tx, id); err != nil {
			return err
		}
		if len(cmds) == 0 {
			return errInvalid("The campaign has no commands.")
		}
		first := cmds[0].Sequence
		if err := setStatus(ctx, tx, id, map[string]any{"status": "running", "started_at": now, "completed_at": nil}); err != nil {
			return err
		}
		cs.cacheCommands(ctx, id, cmds)
		if cards, err = cs.query.InitializeCampaign(ctx, tx, id, first, now); err != nil {
			return err
		}
		if cards == 0 {
			return errInvalid("The campaign has no target cards.")
		}
		return forEachTargetBatch(ctx, tx, id, cs.shardSize, func(batch []uuid.UUID) error {
			events := make([]pipeline.CardEvent, 0, len(batch))
			for _, cardID := range batch {
				events = append(events, activation(id, cardID, first, 0, now))
			}
			return cs.createShards(ctx, tx, id, events)
		})
	})
	if err != nil {
		return err
	}
	cs.announce(ctx, id, "running")
	cs.logger.Info("campaign started", zap.String("campaign_id", id.String()), zap.Int64("cards", cards))
	return nil
}

// PauseCampaign moves a running campaign to paused.
func (cs *CampaignService) PauseCampaign(ctx context.Context, id uuid.UUID) error {
	err := cs.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		camp, err := lockCampaign(ctx, tx, id)
		if err != nil {
			return err
		}
		if camp.Status != "running" {
			return errConflict("The campaign is %s; only a running campaign can pause.", camp.Status)
		}
		return setStatus(ctx, tx, id, map[string]any{"status": "paused"})
	})
	if err != nil {
		return err
	}
	cs.announce(ctx, id, "paused")
	return nil
}

// ResumeCampaign moves a paused campaign to running and makes shards for its
// pending and queued cards. Cards awaiting a response keep waiting.
func (cs *CampaignService) ResumeCampaign(ctx context.Context, id uuid.UUID) error {
	now := time.Now()
	err := cs.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		camp, err := lockCampaign(ctx, tx, id)
		if err != nil {
			return err
		}
		if camp.Status != "paused" {
			return errConflict("The campaign is %s; only a paused campaign can resume.", camp.Status)
		}
		cmds, err := loadCommands(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := setStatus(ctx, tx, id, map[string]any{"status": "running"}); err != nil {
			return err
		}
		cs.cacheCommands(ctx, id, cmds)
		return cs.activateWaiting(ctx, tx, id, cmds, now)
	})
	if err != nil {
		return err
	}
	cs.announce(ctx, id, "running")
	return nil
}

// activateWaiting makes shards for the cards in pending or queued. They
// replace the campaign's shards not yet claimed, whose cards they include.
func (cs *CampaignService) activateWaiting(ctx context.Context, tx *gorm.DB, id uuid.UUID, cmds []db.CampaignCommand, now time.Time) error {
	if err := tx.WithContext(ctx).Where("campaign_id = ? AND status = ?", id, "pending").
		Delete(&db.CampaignShard{}).Error; err != nil {
		return fmt.Errorf("drop unclaimed shards: %w", err)
	}
	states, err := cs.query.ListCardStates(ctx, tx, id, statusesToActivate)
	if err != nil {
		return err
	}
	events := make([]pipeline.CardEvent, 0, len(states))
	for _, st := range states {
		step := st.CurrentStep
		if step == 0 && len(cmds) > 0 {
			step = cmds[0].Sequence
		}
		events = append(events, activation(id, st.CardID, step, st.RetryCount, now))
	}
	return cs.createShards(ctx, tx, id, events)
}

// AbortCampaign ends a campaign that has not finished: its unfinished cards
// become skipped and their leases are released.
func (cs *CampaignService) AbortCampaign(ctx context.Context, id uuid.UUID) error {
	now := time.Now()
	err := cs.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		camp, err := lockCampaign(ctx, tx, id)
		if err != nil {
			return err
		}
		if !slices.Contains(abortableStatuses, camp.Status) {
			return errConflict("The campaign is %s and has already ended.", camp.Status)
		}
		if err := setStatus(ctx, tx, id, map[string]any{"status": "aborted", "completed_at": now}); err != nil {
			return err
		}
		_, err = cs.query.AbortCampaign(ctx, tx, id, now)
		return err
	})
	if err != nil {
		return err
	}
	cs.announce(ctx, id, "aborted")
	return nil
}

// RetryFailed puts the failed cards back to pending at the first command and
// runs the campaign again. Allowed for completed_with_errors and failed
// campaigns, and for running or paused campaigns that have failed cards.
func (cs *CampaignService) RetryFailed(ctx context.Context, id uuid.UUID) error {
	now := time.Now()
	err := cs.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		camp, err := lockCampaign(ctx, tx, id)
		if err != nil {
			return err
		}
		switch camp.Status {
		case "completed_with_errors", "failed", "running", "paused":
		default:
			return errConflict("The campaign is %s; there are no failed cards to retry.", camp.Status)
		}
		cmds, err := loadCommands(ctx, tx, id)
		if err != nil {
			return err
		}
		if len(cmds) == 0 {
			return errInvalid("The campaign has no commands.")
		}
		first := cmds[0].Sequence
		reset, err := cs.query.ResetFailedCards(ctx, tx, id, first, now)
		var differ *store.TotalsError
		if errors.As(err, &differ) {
			cs.logger.Warn("retry refused", zap.String("campaign_id", id.String()), zap.Error(err))
			return errConflict("%d of the campaign's %d cards are no longer stored in detail, so it cannot be retried.",
				differ.Totals.Total-differ.States.Total, differ.Totals.Total)
		}
		if err != nil {
			return err
		}
		if len(reset) == 0 {
			return errConflict("The campaign has no failed cards.")
		}
		if cs.coord != nil {
			for _, cardID := range reset {
				cs.coord.ForgetCardState(id.String(), cardID.String())
			}
		}
		if err := setStatus(ctx, tx, id, map[string]any{"status": "running", "completed_at": nil}); err != nil {
			return err
		}
		cs.cacheCommands(ctx, id, cmds)
		if camp.Status == "paused" {
			return cs.activateWaiting(ctx, tx, id, cmds, now)
		}
		events := make([]pipeline.CardEvent, 0, len(reset))
		for _, cardID := range reset {
			events = append(events, activation(id, cardID, first, 0, now))
		}
		return cs.createShards(ctx, tx, id, events)
	})
	if err != nil {
		return err
	}
	cs.announce(ctx, id, "running")
	return nil
}

// RunScheduler starts scheduled campaigns whose time has come, every 5 s,
// until ctx ends.
func (cs *CampaignService) RunScheduler(ctx context.Context) {
	ticker := time.NewTicker(schedulerInterval)
	defer ticker.Stop()
	for {
		cs.startDue(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// A campaign that still needs its approval waits past its time and starts
// once approved.
func (cs *CampaignService) startDue(ctx context.Context) {
	settings, err := loadSettings(ctx, cs.db)
	if err != nil {
		if ctx.Err() == nil {
			cs.logger.Warn("load scheduled campaigns", zap.Error(err))
		}
		return
	}
	var ids []uuid.UUID
	if err := cs.db.WithContext(ctx).Model(&db.Campaign{}).
		Where("status = ? AND scheduled_at <= ?", "scheduled", time.Now()).
		Where("NOT ("+approvalPendingSQL(settings.StartApproval)+")").
		Order("scheduled_at").Pluck("id", &ids).Error; err != nil {
		if ctx.Err() == nil {
			cs.logger.Warn("load scheduled campaigns", zap.Error(err))
		}
		return
	}
	for _, id := range ids {
		if err := cs.StartCampaign(ctx, id); err != nil {
			cs.logger.Warn("start scheduled campaign", zap.String("campaign_id", id.String()), zap.Error(err))
			AuditEngine(ctx, cs.db, cs.logger, "campaign.start", "campaign", id.String(), "Scheduled start failed: "+err.Error())
			continue
		}
		AuditEngine(ctx, cs.db, cs.logger, "campaign.start", "campaign", id.String(), "Started at its scheduled time")
	}
}

// forEachTargetBatch calls fn with the campaign's target card IDs in batches,
// ordered by card ID.
func forEachTargetBatch(ctx context.Context, tx *gorm.DB, campaignID uuid.UUID, batchSize int, fn func([]uuid.UUID) error) error {
	var after uuid.UUID
	for {
		var batch []uuid.UUID
		if err := tx.WithContext(ctx).Model(&db.CampaignTarget{}).
			Where("campaign_id = ? AND card_id > ?", campaignID, after).
			Order("card_id").Limit(batchSize).Pluck("card_id", &batch).Error; err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		if err := fn(batch); err != nil {
			return err
		}
		if len(batch) < batchSize {
			return nil
		}
		after = batch[len(batch)-1]
	}
}
