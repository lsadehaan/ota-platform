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
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"ota-platform/internal/cardgroup"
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

// errWriterStopped answers a durable write whose batch could not be stored
// before the writer stopped.
var errWriterStopped = errors.New("card state writer stopped before the change was stored")

// RunCardStateWriter consumes CardStateChange events from the channel and
// appends them to card_states in batches.
// It flushes when the batch reaches cfg.MaxBatch or the flush interval fires,
// and at once when a change waits for its commit (Done set): it then takes
// what else is queued along (group commit), so the wait is about one write.
func RunCardStateWriter(ctx context.Context, ch <-chan pipeline.CardStateChange, database *gorm.DB, cfg CardStateWriterConfig, logger *zap.Logger) {
	meter := otel.Meter("ota-engine")
	rowsWritten, _ := meter.Int64Counter("ota.state_writer.rows_written",
		metric.WithDescription("card_states rows written"))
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

// writeCardStateBatch appends the newest change of each card and campaign in
// the batch to card_states. A change has its time from the moment it happened,
// so writing it again finds the row that is already there.
func writeCardStateBatch(ctx context.Context, database *gorm.DB, events []pipeline.CardStateChange, logger *zap.Logger) error {
	type key struct{ cardID, campaignID string }
	latest := make(map[key]*pipeline.CardStateChange, len(events))
	for i := range events {
		ev := &events[i]
		k := key{ev.CardID, ev.CampaignID}
		if old, ok := latest[k]; !ok || ev.TransitionSeq > old.TransitionSeq ||
			(ev.TransitionSeq == old.TransitionSeq && ev.Timestamp.After(old.Timestamp)) {
			latest[k] = ev
		}
	}

	n := len(latest)
	var (
		campaigns, cards     = make([]uuid.UUID, 0, n), make([]uuid.UUID, 0, n)
		groups               = make([]int16, 0, n)
		seqs, counters       = make([]int64, 0, n), make([]int64, 0, n)
		times                = make([]time.Time, 0, n)
		status, errs, mayRun = make([]string, 0, n), make([]string, 0, n), make([]string, 0, n)
		steps, retries       = make([]int32, 0, n), make([]int32, 0, n)
		msgs                 = make([]*uuid.UUID, 0, n)
		pors                 = make([]*string, 0, n)
	)
	for _, ev := range latest {
		card, err := uuid.Parse(ev.CardID)
		camp, campErr := uuid.Parse(ev.CampaignID)
		if err != nil || campErr != nil {
			logger.Error("card state without a card or campaign id", zap.String("card_id", ev.CardID), zap.String("campaign_id", ev.CampaignID))
			continue
		}
		var por *string
		if ev.PoR != nil {
			b, err := json.Marshal(ev.PoR)
			if err != nil {
				return fmt.Errorf("marshal PoR: %w", err)
			}
			s := string(b)
			por = &s
		}
		campaigns, cards, groups = append(campaigns, camp), append(cards, card), append(groups, cardgroup.Of(card))
		seqs, counters, times = append(seqs, ev.TransitionSeq), append(counters, ev.Counter), append(times, ev.Timestamp)
		status, errs, mayRun = append(status, ev.Status), append(errs, ev.LastError), append(mayRun, strings.Join(ev.MayHaveRun, ","))
		steps, retries = append(steps, int32(ev.CurrentStep)), append(retries, int32(ev.RetryCount))
		msgs, pors = append(msgs, optionalID(ev.LastMsgID)), append(pors, por)
	}
	if len(cards) == 0 {
		return nil
	}
	return withPgx(ctx, database, func(conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, `
			INSERT INTO card_states (campaign_id, card_group, card_id, transition_seq, updated_at, status, current_step,
				retry_count, counter, last_msg_id, last_error, may_have_run, por)
			SELECT * FROM unnest($1::uuid[], $2::smallint[], $3::uuid[], $4::bigint[], $5::timestamptz[], $6::text[], $7::int[],
				$8::int[], $9::bigint[], $10::uuid[], $11::text[], $12::text[], $13::jsonb[])
			ON CONFLICT DO NOTHING`,
			campaigns, groups, cards, seqs, times, status, steps, retries, counters, msgs, errs, mayRun, pors)
		return err
	})
}
