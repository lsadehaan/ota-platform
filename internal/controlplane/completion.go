package controlplane

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	"go.uber.org/zap"

	"ota-platform/internal/store"
)

const (
	completionInterval = 2 * time.Second
	// recheckTotals is when a campaign with wrong totals is counted again.
	recheckTotals = 5 * time.Minute
)

// CampaignFinisher finds and closes the campaigns whose cards are all final.
type CampaignFinisher interface {
	CampaignsDone(ctx context.Context) ([]uuid.UUID, error)
	// FinishCampaign returns the campaign's final status, or "" if it is not
	// done after all, and a store.TotalsError if its totals are wrong.
	FinishCampaign(ctx context.Context, id uuid.UUID) (string, store.CampaignStats, error)
}

// RunCompletionChecker closes running campaigns whose cards are all final,
// every 2 s until ctx ends.
//
// The totals say when that is. Before the campaign is closed its card states
// are counted once: totals that differ are an error. The campaign then stays
// running, /debug/stuck lists it, and the log and the metric
// ota.campaign.totals_wrong say what is wrong.
func RunCompletionChecker(ctx context.Context, first func() bool, campaigns CampaignFinisher, wsHub *WSHub, logger *zap.Logger) {
	wrong, _ := otel.Meter("ota-engine").Int64Counter("ota.campaign.totals_wrong",
		metric.WithDescription("Finished campaigns whose totals differ from their card states"))
	recheck := map[uuid.UUID]time.Time{}
	ticker := time.NewTicker(completionInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
		if first() {
			finishDone(ctx, campaigns, recheck, wrong, wsHub, logger)
		}
	}
}

func finishDone(ctx context.Context, campaigns CampaignFinisher, recheck map[uuid.UUID]time.Time, wrong metric.Int64Counter, wsHub *WSHub, logger *zap.Logger) {
	ids, err := campaigns.CampaignsDone(ctx)
	if err != nil {
		if ctx.Err() == nil {
			logger.Warn("completion check", zap.Error(err))
		}
		return
	}
	for _, id := range ids {
		if time.Now().Before(recheck[id]) {
			continue
		}
		status, stats, err := campaigns.FinishCampaign(ctx, id)
		var differ *store.TotalsError
		switch {
		case errors.As(err, &differ):
			recheck[id] = time.Now().Add(recheckTotals)
			wrong.Add(ctx, 1)
			logger.Error("campaign not closed: its totals are wrong", zap.String("campaign_id", id.String()),
				zap.Any("totals", differ.Totals), zap.Any("card_states", differ.States))
			continue
		case err != nil:
			logger.Warn("close campaign", zap.String("campaign_id", id.String()), zap.Error(err))
			continue
		case status == "":
			continue // paused, aborted or retried meanwhile
		}
		delete(recheck, id)
		logger.Info("campaign finished", zap.String("campaign_id", id.String()), zap.String("status", status),
			zap.Int64("completed", stats.Completed), zap.Int64("failed", stats.Failed), zap.Int64("unknown", stats.Unknown))
		wsHub.Broadcast(&WSEvent{Type: "campaign_completed", CampaignID: id.String(), Data: map[string]interface{}{"status": status}})
	}
}
