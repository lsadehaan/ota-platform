package pgstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"ota-platform/internal/pipeline"
)

// CardStateWriterConfig holds tuning parameters for the batched card state writer.
type CardStateWriterConfig struct {
	MaxBatch      int
	FlushInterval time.Duration
	// A batch that cannot be written is retried, never dropped. When the
	// writes keep failing for FailStop, OnFatal is called: the engine stops
	// rather than run on with a memory the database no longer matches.
	FailStop time.Duration
	OnFatal  func(error)
}

// DefaultCardStateWriterConfig returns a CardStateWriterConfig populated from
// environment variables with sensible defaults. OnFatal is left to the caller.
func DefaultCardStateWriterConfig() CardStateWriterConfig {
	return CardStateWriterConfig{
		MaxBatch:      envIntPgstore("ENGINE_STATE_WRITER_BATCH", 10000),
		FlushInterval: time.Duration(envIntPgstore("ENGINE_STATE_WRITER_FLUSH_MS", 2000)) * time.Millisecond,
		FailStop:      time.Duration(envIntPgstore("ENGINE_STATE_WRITER_FAILSTOP_SEC", 30)) * time.Second,
	}
}

// errWriterStopped answers a durable write whose batch could not be stored
// before the writer stopped.
var errWriterStopped = errors.New("card state writer stopped before the change was stored")

// RunCardStateWriter consumes CardStateChange events from the channel and
// batch-appends them to card_execution_states (campaign_stats is a view over it).
// It flushes when the batch reaches cfg.MaxBatch or the flush interval fires,
// and at once when a change waits for its commit (Done set): it then takes
// what else is queued along (group commit), so the wait is about one write.
func RunCardStateWriter(ctx context.Context, ch <-chan pipeline.CardStateChange, database *gorm.DB, cfg CardStateWriterConfig, logger *zap.Logger) {
	meter := otel.Meter("ota-engine")
	rowsWritten, _ := meter.Int64Counter("ota.state_writer.rows_written",
		metric.WithDescription("Total card_execution_states rows written"))
	flushDuration, _ := meter.Float64Histogram("ota.state_writer.flush_duration_ms",
		metric.WithDescription("Duration of card state writer flush in ms"))
	batchSizeHist, _ := meter.Float64Histogram("ota.state_writer.batch_size",
		metric.WithDescription("Number of events per flush"))
	writeFailures, _ := meter.Int64Counter("ota.state_writer.write_failures",
		metric.WithDescription("Failed card state batch writes (each is retried)"))

	batch := make([]pipeline.CardStateChange, 0, cfg.MaxBatch)
	ticker := time.NewTicker(cfg.FlushInterval)
	defer ticker.Stop()

	// write stores the batch, retrying until it succeeds, ctx ends or the
	// failures outlast cfg.FailStop.
	write := func() error {
		backoff := 50 * time.Millisecond
		var failingSince time.Time
		for {
			start := time.Now()
			err := writeCardStateBatch(ctx, database, batch, logger)
			if err == nil {
				if flushDuration != nil {
					flushDuration.Record(ctx, float64(time.Since(start).Microseconds())/1000.0)
				}
				if batchSizeHist != nil {
					batchSizeHist.Record(ctx, float64(len(batch)))
				}
				if rowsWritten != nil {
					rowsWritten.Add(ctx, int64(len(batch)))
				}
				return nil
			}
			if writeFailures != nil {
				writeFailures.Add(context.Background(), 1)
			}
			if failingSince.IsZero() {
				failingSince = start
			}
			if cfg.FailStop > 0 && time.Since(failingSince) >= cfg.FailStop {
				logger.Error("card state writes keep failing, stopping", zap.Error(err),
					zap.Int("batch_size", len(batch)), zap.Duration("failing_for", time.Since(failingSince)))
				if cfg.OnFatal != nil {
					cfg.OnFatal(err)
				}
				return err
			}
			logger.Error("card state batch write failed, retrying", zap.Error(err),
				zap.Int("batch_size", len(batch)), zap.Duration("retry_in", backoff))
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return err
			}
			backoff = min(2*backoff, 5*time.Second)
		}
	}

	flush := func() {
		if len(batch) == 0 {
			return
		}
		err := write()
		if err != nil {
			logger.Error("card state batch not stored", zap.Error(err), zap.Int("batch_size", len(batch)))
			err = fmt.Errorf("%w: %v", errWriterStopped, err)
		}
		for _, ev := range batch {
			if ev.Done != nil {
				ev.Done <- err
			}
		}
		clear(batch)
		batch = batch[:0]
	}

	// takeQueued moves what is already queued into the batch, without waiting.
	takeQueued := func() {
		for len(batch) < cfg.MaxBatch {
			select {
			case ev, ok := <-ch:
				if !ok {
					return
				}
				batch = append(batch, ev)
			default:
				return
			}
		}
	}

	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				flush()
				return
			}
			batch = append(batch, ev)
			if ev.Done != nil {
				takeQueued()
				flush()
			} else if len(batch) >= cfg.MaxBatch {
				flush()
			}
		case <-ticker.C:
			flush()
		case <-ctx.Done():
			// Shutdown: take what is still queued and write it with a live
			// context (ctx is cancelled and would fail every query).
			flushCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			ctx = flushCtx
			for {
				takeQueued()
				if len(batch) == 0 {
					break
				}
				flush()
			}
			cancel()
			return
		}
	}
}

// writeCardStateBatch deduplicates events per (card_id, campaign_id), appends
// card_execution_states rows (no UPDATEs).
func writeCardStateBatch(ctx context.Context, database *gorm.DB, events []pipeline.CardStateChange, logger *zap.Logger) error {
	// Deduplicate: keep the latest event per (card_id, campaign_id) by TransitionSeq.
	type key struct{ cardID, campaignID string }
	latest := make(map[key]*pipeline.CardStateChange, len(events))
	for i := range events {
		ev := &events[i]
		k := key{ev.CardID, ev.CampaignID}
		if existing, ok := latest[k]; !ok {
			latest[k] = ev
		} else if ev.TransitionSeq > existing.TransitionSeq ||
			(ev.TransitionSeq == existing.TransitionSeq && ev.Timestamp.After(existing.Timestamp)) {
			latest[k] = ev
		}
	}

	// Build COPY rows for card_execution_states.
	columns := []string{
		"card_id", "campaign_id", "status", "current_step", "retry_count",
		"last_msg_id", "last_smpp_id", "last_error", "transition_seq", "updated_at", "por",
		"counter", "may_have_run",
	}
	copyRows := make([][]interface{}, 0, len(latest))
	for _, ev := range latest {
		cardID, err := uuid.Parse(ev.CardID)
		if err != nil {
			logger.Warn("skip card state: bad card_id", zap.String("card_id", ev.CardID), zap.Error(err))
			continue
		}
		campID, err := uuid.Parse(ev.CampaignID)
		if err != nil {
			logger.Warn("skip card state: bad campaign_id", zap.String("campaign_id", ev.CampaignID), zap.Error(err))
			continue
		}

		var lastMsgID *uuid.UUID
		if ev.LastMsgID != "" {
			if parsed, pErr := uuid.Parse(ev.LastMsgID); pErr == nil {
				lastMsgID = &parsed
			}
		}

		var por interface{}
		if ev.PoR != nil {
			if b, err := json.Marshal(ev.PoR); err == nil {
				por = string(b)
			}
		}
		copyRows = append(copyRows, []interface{}{
			cardID, campID, ev.Status, ev.CurrentStep, ev.RetryCount,
			lastMsgID, ev.LastSMPPID, ev.LastError, ev.TransitionSeq, ev.Timestamp, por,
			ev.Counter, strings.Join(ev.MayHaveRun, ","),
		})
	}

	if len(copyRows) == 0 {
		return nil
	}

	// Write card_execution_states via COPY (temp table → INSERT ON CONFLICT DO NOTHING).
	if len(copyRows) > 0 {
		if err := flushCardStatesCopy(ctx, database, columns, copyRows, logger); err != nil {
			return err
		}
	}

	return nil
}

// flushCardStatesCopy uses pgx COPY FROM STDIN directly into
// card_execution_states (append-only). Each row has a unique
// (card_id, campaign_id, transition_seq) so no conflicts occur.
func flushCardStatesCopy(ctx context.Context, database *gorm.DB, columns []string, copyRows [][]interface{}, logger *zap.Logger) error {
	sqlDB, err := database.DB()
	if err != nil {
		return fmt.Errorf("get sql.DB: %w", err)
	}
	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		return fmt.Errorf("get conn: %w", err)
	}
	defer func() { _ = conn.Close() }()

	return conn.Raw(func(driverConn interface{}) error {
		stdlibConn, ok := driverConn.(*stdlib.Conn)
		if !ok {
			return flushCardStatesFallback(ctx, database, columns, copyRows)
		}
		pgxConn := stdlibConn.Conn()

		_, err := pgxConn.CopyFrom(ctx,
			pgx.Identifier{"card_execution_states"},
			columns,
			pgx.CopyFromRows(copyRows),
		)
		if err != nil {
			// Duplicate on crash recovery — fall back to INSERT ON CONFLICT DO NOTHING.
			logger.Warn("COPY failed, falling back to bulk INSERT", zap.Error(err))
			return flushCardStatesFallback(ctx, database, columns, copyRows)
		}
		return nil
	})
}

// flushCardStatesFallback uses bulk INSERT when pgx COPY is unavailable.
// Chunks rows to stay under PostgreSQL's 65,535 bind parameter limit.
func flushCardStatesFallback(ctx context.Context, database *gorm.DB, _ []string, copyRows [][]interface{}) error {
	const cols = 13
	const maxRows = 65535 / cols // 5041 rows per chunk

	for start := 0; start < len(copyRows); start += maxRows {
		end := start + maxRows
		if end > len(copyRows) {
			end = len(copyRows)
		}
		chunk := copyRows[start:end]

		placeholders := make([]string, 0, len(chunk))
		args := make([]interface{}, 0, len(chunk)*cols)
		for i, row := range chunk {
			base := i * cols
			placeholders = append(placeholders, fmt.Sprintf(
				"($%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d::jsonb,$%d,$%d)",
				base+1, base+2, base+3, base+4, base+5,
				base+6, base+7, base+8, base+9, base+10, base+11, base+12, base+13,
			))
			args = append(args, row...)
		}

		sql := fmt.Sprintf(`INSERT INTO card_execution_states
			(card_id, campaign_id, status, current_step, retry_count,
			 last_msg_id, last_smpp_id, last_error, transition_seq, updated_at, por,
			 counter, may_have_run)
			VALUES %s
			ON CONFLICT (card_id, campaign_id, transition_seq) DO NOTHING`,
			strings.Join(placeholders, ","))

		if err := database.WithContext(ctx).Exec(sql, args...).Error; err != nil {
			return err
		}
	}
	return nil
}
