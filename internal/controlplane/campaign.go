package controlplane

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"ota-platform/internal/cluster"
	"ota-platform/internal/db"
	"ota-platform/internal/execstate"
	"ota-platform/internal/store"
)

const (
	schedulerInterval = 5 * time.Second
)

// The campaign statuses the actions start from.
var (
	startableStatuses = []string{"draft", "scheduled"}
	abortableStatuses = []string{"draft", "scheduled", "running", "paused"}
)

// CampaignService runs the campaign lifecycle: start, pause, resume, abort,
// retry and scheduled starts. The engine that owns the cards finds out by
// polling (campaigns.status, work_rev) and does the rest; it also sets the
// completion.
type CampaignService struct {
	db     *gorm.DB
	coord  CoordinationStore
	query  QueryStore
	wsHub  *WSHub
	peers  *cluster.Peers // the other engines; nil in tests
	logger *zap.Logger
}

// NewCampaignService creates a new CampaignService.
func NewCampaignService(database *gorm.DB, coord CoordinationStore, queryStore QueryStore, wsHub *WSHub, logger *zap.Logger) *CampaignService {
	return &CampaignService{db: database, coord: coord, query: queryStore, wsHub: wsHub, logger: logger}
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

// moreWork: the campaign has cards to send that its engine has not loaded.
var moreWork = gorm.Expr("work_rev + 1")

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

// announce tells this engine and the WebSocket clients the new status.
func (cs *CampaignService) announce(id uuid.UUID, status string) {
	if cs.coord != nil {
		cs.coord.Poke()
	}
	if cs.peers != nil {
		// Without it they see the change within half a second.
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), askTimeout)
			defer cancel()
			if err := cs.peers.All(ctx, "poke", nil, nil); err != nil {
				cs.logger.Debug("tell the other engines", zap.Error(err))
			}
		}()
	}
	if cs.wsHub != nil {
		cs.wsHub.Broadcast(&WSEvent{Type: "campaign_status", CampaignID: id.String(), Data: map[string]any{"status": status}})
	}
}

// StartCampaign moves a draft or scheduled campaign to running: it writes the
// first card states in the same transaction.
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
		if err := setStatus(ctx, tx, id, map[string]any{"status": "running", "started_at": now, "completed_at": nil, "work_rev": moreWork}); err != nil {
			return err
		}
		cs.cacheCommands(ctx, id, cmds)
		if cards, err = cs.query.InitializeCampaign(ctx, tx, id, first, now); err != nil {
			return err
		}
		if cards == 0 {
			return errInvalid("The campaign has no target cards.")
		}
		return nil
	})
	if err != nil {
		return err
	}
	cs.announce(id, "running")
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
	cs.announce(id, "paused")
	return nil
}

// ResumeCampaign moves a paused campaign to running. The engine goes on with
// its pending and queued cards; cards awaiting a response kept waiting.
func (cs *CampaignService) ResumeCampaign(ctx context.Context, id uuid.UUID) error {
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
		return nil
	})
	if err != nil {
		return err
	}
	cs.announce(id, "running")
	return nil
}

// AbortCampaign ends a campaign that has not finished: its unfinished cards
// become skipped, and nothing is sent any more once this returns, except an
// SMS whose send was already stored.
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
	cs.announce(id, "aborted")
	return nil
}

// RetryFailed puts the failed cards back to pending at the first command and
// runs the campaign again. Allowed for completed_with_errors and failed
// campaigns, and for running or paused campaigns that have failed cards.
func (cs *CampaignService) RetryFailed(ctx context.Context, id uuid.UUID) error {
	now := time.Now()
	err := cs.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT pg_advisory_xact_lock_shared(?)", retentionLock).Error; err != nil {
			return err
		}
		camp, err := lockCampaign(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := cardResultsKept(ctx, tx, id); err != nil {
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
		if err := setStatus(ctx, tx, id, map[string]any{"status": "running", "completed_at": nil, "work_rev": moreWork}); err != nil {
			return err
		}
		cs.cacheCommands(ctx, id, cmds)
		return nil
	})
	if err != nil {
		return err
	}
	cs.announce(id, "running")
	return nil
}

// RunScheduler starts scheduled campaigns whose time has come, every 5 s,
// until ctx ends.
func (cs *CampaignService) RunScheduler(ctx context.Context) {
	ticker := time.NewTicker(schedulerInterval)
	defer ticker.Stop()
	for {
		if cs.peers == nil || cs.peers.First() {
			cs.startDue(ctx)
		}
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
