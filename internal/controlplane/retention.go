package controlplane

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

const retentionInterval = time.Hour

// retentionLock lets one engine at a time delete old data. A retry of an ended
// campaign and a reader of card results hold it shared: the states must not go
// meanwhile.
const retentionLock = 74211

// RunRetention deletes old messages and card results, now and every hour until
// ctx ends.
func RunRetention(ctx context.Context, database *gorm.DB, logger *zap.Logger) {
	t := time.NewTicker(retentionInterval)
	defer t.Stop()
	for {
		if err := ApplyRetention(ctx, database, logger); err != nil && ctx.Err() == nil {
			logger.Error("old messages and card results not deleted", zap.Error(err))
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// campaignStart is the time from which on a campaign has card states and
// messages (the hour: clocks of engines differ).
const campaignStart = "COALESCE(started_at, created_at) - INTERVAL '1 hour'"

// The data goes a day (a chunk) at a time. These say up to when, for a number
// of days; TimescaleDB's own retention policy knows only the age.
const (
	// A message goes by its own age, but none since the start of the oldest
	// campaign that runs or is paused: its engine still reads them.
	messagesUntil = `SELECT LEAST(now() - make_interval(days => ?),
		(SELECT min(` + campaignStart + `) FROM campaigns WHERE status IN ('running', 'paused')))`
	// Card results go by the end of their campaign, so that a campaign has all
	// of them or none (card_results_deleted_at).
	resultsUntil = `SELECT LEAST(now() - make_interval(days => @days),
		(SELECT min(` + campaignStart + `) FROM campaigns WHERE status IN ('running', 'paused')
			OR status NOT IN ('draft', 'scheduled') AND COALESCE(completed_at, updated_at) > now() - make_interval(days => @days)))`
)

// losesResults are the campaigns c whose card results go with the days up to ?.
const losesResults = campaignStart + ` < ? AND card_results_deleted_at IS NULL
	AND EXISTS (SELECT 1 FROM campaign_totals t WHERE t.campaign_id = c.id)`

// deletable is the end of the last day of the table that lies before until, or
// nil if there is nothing to delete.
func deletable(tx *gorm.DB, table string, until time.Time) (*time.Time, error) {
	var end sql.NullTime
	err := tx.Raw(`SELECT max(range_end) FROM timescaledb_information.chunks WHERE hypertable_name = ? AND range_end <= ?`,
		table, until).Row().Scan(&end)
	if err != nil || !end.Valid {
		return nil, err
	}
	return &end.Time, nil
}

// resultsToDelete says which card results a period of days deletes now: those
// of campaigns from before the time (nil: none), and how many campaigns lose
// them.
func resultsToDelete(tx *gorm.DB, days int) (before *time.Time, campaigns int64, err error) {
	if days == 0 {
		return nil, 0, nil
	}
	var until time.Time
	if err := tx.Raw(resultsUntil, sql.Named("days", days)).Row().Scan(&until); err != nil {
		return nil, 0, err
	}
	if before, err = deletable(tx, "card_states", until); err != nil || before == nil {
		return nil, 0, err
	}
	err = tx.Raw("SELECT count(*) FROM campaigns c WHERE "+losesResults, *before).Scan(&campaigns).Error
	return before, campaigns, err
}

// ApplyRetention deletes the messages and card results that are older than the
// settings say; 0 days keeps everything. The audit trail tells which card
// results went.
func ApplyRetention(ctx context.Context, database *gorm.DB, logger *zap.Logger) error {
	return database.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var mine bool
		if err := tx.Raw("SELECT pg_try_advisory_xact_lock(?)", retentionLock).Scan(&mine).Error; err != nil || !mine {
			return err
		}
		s, err := loadSettings(ctx, tx)
		if err != nil {
			return err
		}
		if s.MessageRetentionDays > 0 {
			var until time.Time
			if err := tx.Raw(messagesUntil, s.MessageRetentionDays).Row().Scan(&until); err != nil {
				return err
			}
			before, err := deletable(tx, "message_events", until)
			if err != nil {
				return err
			}
			if before != nil {
				if err := dropBefore(tx, "message_events", *before); err != nil {
					return err
				}
				if err := tx.Exec("UPDATE engine_settings SET message_events_deleted_before = GREATEST(message_events_deleted_before, ?)", *before).Error; err != nil {
					return err
				}
			}
		}
		if s.CardStateRetentionFrom != nil && time.Now().Before(*s.CardStateRetentionFrom) {
			return nil
		}
		before, campaigns, err := resultsToDelete(tx, s.CardStateRetentionDays)
		if err != nil || before == nil {
			return err
		}
		if err := dropBefore(tx, "card_states", *before); err != nil {
			return err
		}
		if err := tx.Exec("UPDATE campaigns c SET card_results_deleted_at = now() WHERE "+losesResults, *before).Error; err != nil {
			return err
		}
		if campaigns > 0 {
			AuditEngine(ctx, tx, logger, "card_results.delete", "settings", "engine", fmt.Sprintf(
				"Card results of %s from before %s deleted, kept for %d days", campaignCount(campaigns), before.UTC().Format(time.DateOnly), s.CardStateRetentionDays))
		}
		return nil
	})
}

// dropBefore deletes the table's days up to before.
func dropBefore(tx *gorm.DB, table string, before time.Time) error {
	if err := tx.Exec("SELECT drop_chunks(?::regclass, older_than => ?::timestamptz)", table, before).Error; err != nil {
		return fmt.Errorf("delete old chunks of %s: %w", table, err)
	}
	return nil
}

// withCardResults runs fn in a transaction in which the campaign's card
// results stay. It returns an error for a person if there is no such campaign
// or they have been deleted. fn must use tx for all it reads: a second
// connection could wait for the ones that others hold here.
func withCardResults(ctx context.Context, database *gorm.DB, id uuid.UUID, fn func(tx *gorm.DB) error) error {
	return database.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT pg_advisory_xact_lock_shared(?)", retentionLock).Error; err != nil {
			return err
		}
		var gone []bool
		if err := tx.Raw("SELECT card_results_deleted_at IS NOT NULL FROM campaigns WHERE id = ?", id).Scan(&gone).Error; err != nil {
			return err
		}
		if len(gone) == 0 {
			return errNotFound("No campaign with this ID.")
		}
		if gone[0] {
			return newError(http.StatusGone, "The card results of this campaign were deleted after the retention period. Its totals are kept.")
		}
		return fn(tx)
	})
}

func campaignCount(n int64) string {
	if n == 1 {
		return "1 campaign"
	}
	return fmt.Sprintf("%d campaigns", n)
}

// deletedFrom says whether a campaign with this start is from before the time.
func deletedFrom(start time.Time, before *time.Time) bool {
	return before != nil && start.Add(-time.Hour).Before(*before)
}
