package pgstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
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
	// Engine is the claim under which the states are stored (Owner.ID). When
	// it is gone or does not cover the cards, nothing is stored and OnFatal is
	// called at once.
	Engine uuid.UUID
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
	// failures outlast cfg.FailStop. It returns why single changes were left out.
	write := func() (refusals, error) {
		backoff := 50 * time.Millisecond
		var failingSince time.Time
		for {
			start := time.Now()
			refused, err := writeCardStateBatch(ctx, database, cfg.Engine, batch, logger)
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
				return refused, nil
			}
			if writeFailures != nil {
				writeFailures.Add(context.Background(), 1)
			}
			if failingSince.IsZero() {
				failingSince = start
			}
			if errors.Is(err, ErrNotOwner) || cfg.FailStop > 0 && time.Since(failingSince) >= cfg.FailStop {
				logger.Error("card state writes keep failing, stopping", zap.Error(err),
					zap.Int("batch_size", len(batch)), zap.Duration("failing_for", time.Since(failingSince)))
				if cfg.OnFatal != nil {
					cfg.OnFatal(err)
				}
				return nil, err
			}
			logger.Error("card state batch write failed, retrying", zap.Error(err),
				zap.Int("batch_size", len(batch)), zap.Duration("retry_in", backoff))
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return nil, err
			}
			backoff = min(2*backoff, 5*time.Second)
		}
	}

	flush := func() {
		if len(batch) == 0 {
			return
		}
		refused, err := write()
		if err != nil {
			logger.Error("card state batch not stored", zap.Error(err), zap.Int("batch_size", len(batch)))
			err = fmt.Errorf("%w: %w", errWriterStopped, err)
		}
		for _, ev := range batch {
			if ev.Stored != nil && err == nil {
				ev.Stored()
			}
			if ev.Done == nil {
				continue
			}
			if err != nil {
				ev.Done <- err
			} else {
				ev.Done <- refused.of(ev)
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

// refusals says for which campaign and card group no change was stored, and why.
type refusals map[totalsKey]error

type totalsKey struct {
	campaign uuid.UUID
	group    int16
}

func (r refusals) of(ev pipeline.CardStateChange) error {
	if len(r) == 0 {
		return nil
	}
	camp, _ := uuid.Parse(ev.CampaignID)
	card, _ := uuid.Parse(ev.CardID)
	return r[totalsKey{camp, cardgroup.Of(card)}]
}

// errNoTotals: the campaign was never started, or its rows were deleted.
var errNoTotals = errors.New("the campaign has no totals")

// storeStates adds card states and moves the totals of their campaigns along,
// in one statement:
//
//   - claim: the engine's row in engines, with the groups of these cards. Taking
//     cards away from the engine removes the row or changes its groups, and
//     waits for this statement; after that nothing is stored here for them. The
//     lock does not hold up the renewal of the claim.
//   - locked: the rows of the totals, always locked in the same order. After
//     waiting for another transaction Postgres reads them again, so closed is
//     what the abort committed.
//   - added: the states that are not there yet, except of closed campaigns.
//   - moved: for each row really added its card goes from the old to the new
//     status, so a batch that is written again counts once.
const storeStates = `
WITH s AS (
	SELECT * FROM unnest($1::uuid[], $2::smallint[], $3::uuid[], $4::bigint[], $5::timestamptz[], $6::text[], $7::int[],
		$8::int[], $9::bigint[], $10::uuid[], $11::text[], $12::text[], $13::jsonb[], $14::text[])
	AS s(campaign_id, card_group, card_id, transition_seq, updated_at, status, current_step, retry_count, counter,
		last_msg_id, last_error, may_have_run, por, was)
), claim AS MATERIALIZED (
	SELECT id FROM engines WHERE id = $15 AND groups @> $16::smallint[] FOR KEY SHARE
), locked AS MATERIALIZED (
	SELECT t.campaign_id, t.card_group, t.closed FROM campaign_totals t
	JOIN (SELECT DISTINCT campaign_id, card_group FROM s) k USING (campaign_id, card_group)
	WHERE EXISTS (SELECT 1 FROM claim)
	ORDER BY t.campaign_id, t.card_group FOR UPDATE OF t
), added AS (
	INSERT INTO card_states (campaign_id, card_group, card_id, transition_seq, updated_at, status, current_step,
		retry_count, counter, last_msg_id, last_error, may_have_run, por)
	SELECT s.campaign_id, s.card_group, s.card_id, s.transition_seq, s.updated_at, s.status, s.current_step,
		s.retry_count, s.counter, s.last_msg_id, s.last_error, s.may_have_run, s.por
	FROM s JOIN locked l USING (campaign_id, card_group) WHERE NOT l.closed
	ON CONFLICT DO NOTHING
	RETURNING campaign_id, card_group, card_id
), moved AS (
	SELECT campaign_id, card_group,` + movedTotals + `
	FROM added JOIN s USING (campaign_id, card_group, card_id)
	CROSS JOIN LATERAL (VALUES (s.status, 1), (s.was, -1)) AS m(status, n)
	GROUP BY campaign_id, card_group
), counted AS (
	UPDATE campaign_totals t SET ` + addMoved + `
	FROM moved m WHERE t.campaign_id = m.campaign_id AND t.card_group = m.card_group
)
SELECT EXISTS (SELECT 1 FROM claim), l.campaign_id, l.card_group, l.closed FROM (VALUES (1)) one LEFT JOIN locked l ON true`

// movedTotals adds up m(status, n) per column of campaign_totals; addMoved
// adds the result (m) to the row (t).
const (
	movedTotals = `
		COALESCE(sum(m.n) FILTER (WHERE m.status = 'pending'), 0)   AS pending,
		COALESCE(sum(m.n) FILTER (WHERE m.status = 'queued'), 0)    AS queued,
		COALESCE(sum(m.n) FILTER (WHERE m.status IN ('awaiting_dlr', 'awaiting_por', 'awaiting_session', 'in_session')), 0) AS in_progress,
		COALESCE(sum(m.n) FILTER (WHERE m.status = 'completed'), 0) AS completed,
		COALESCE(sum(m.n) FILTER (WHERE m.status = 'failed'), 0)    AS failed,
		COALESCE(sum(m.n) FILTER (WHERE m.status = 'unknown'), 0)   AS unknown,
		COALESCE(sum(m.n) FILTER (WHERE m.status = 'skipped'), 0)   AS skipped`
	addMoved = `pending = t.pending + m.pending, queued = t.queued + m.queued,
		in_progress = t.in_progress + m.in_progress, completed = t.completed + m.completed, failed = t.failed + m.failed,
		unknown = t.unknown + m.unknown, skipped = t.skipped + m.skipped`
)

// writeCardStateBatch appends the newest change of each card and campaign in
// the batch to card_states. A change has its time from the moment it happened,
// so writing it again finds the row that is already there. It returns the
// campaigns and groups whose changes were left out.
func writeCardStateBatch(ctx context.Context, database *gorm.DB, engine uuid.UUID, events []pipeline.CardStateChange, logger *zap.Logger) (refusals, error) {
	type key struct{ cardID, campaignID string }
	latest := make(map[key]*pipeline.CardStateChange, len(events))
	// The status in the database is the one that the first change replaces.
	first := make(map[key]*pipeline.CardStateChange, len(events))
	for i := range events {
		ev := &events[i]
		if ev.CardID == "" {
			continue // a Bus.Drain
		}
		k := key{ev.CardID, ev.CampaignID}
		if old, ok := first[k]; !ok || ev.TransitionSeq < old.TransitionSeq {
			first[k] = ev
		}
		if old, ok := latest[k]; !ok || ev.TransitionSeq > old.TransitionSeq ||
			(ev.TransitionSeq == old.TransitionSeq && ev.Timestamp.After(old.Timestamp)) {
			latest[k] = ev
		}
	}

	n := len(latest)
	var (
		campaigns, cards = make([]uuid.UUID, 0, n), make([]uuid.UUID, 0, n)
		groups           = make([]int16, 0, n)
		seqs, counters   = make([]int64, 0, n), make([]int64, 0, n)
		times            = make([]time.Time, 0, n)
		status, was      = make([]string, 0, n), make([]string, 0, n)
		errs, mayRun     = make([]string, 0, n), make([]string, 0, n)
		steps, retries   = make([]int32, 0, n), make([]int32, 0, n)
		msgs             = make([]*uuid.UUID, 0, n)
		pors             = make([]*string, 0, n)
	)
	for k, ev := range latest {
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
				return nil, fmt.Errorf("marshal PoR: %w", err)
			}
			s := string(b)
			por = &s
		}
		campaigns, cards, groups = append(campaigns, camp), append(cards, card), append(groups, cardgroup.Of(card))
		seqs, counters, times = append(seqs, ev.TransitionSeq), append(counters, ev.Counter), append(times, ev.Timestamp)
		status, was = append(status, ev.Status), append(was, first[k].Was)
		errs, mayRun = append(errs, ev.LastError), append(mayRun, strings.Join(ev.MayHaveRun, ","))
		steps, retries = append(steps, int32(ev.CurrentStep)), append(retries, int32(ev.RetryCount))
		msgs, pors = append(msgs, optionalID(ev.LastMsgID)), append(pors, por)
	}
	if len(cards) == 0 {
		return nil, nil
	}
	distinct := slices.Clone(groups)
	slices.Sort(distinct)
	distinct = slices.Compact(distinct)
	refused := make(refusals)
	for i := range cards {
		refused[totalsKey{campaigns[i], groups[i]}] = errNoTotals
	}
	err := withPgx(ctx, database, func(conn *pgx.Conn) error {
		rows, err := conn.Query(ctx, storeStates,
			campaigns, groups, cards, seqs, times, status, steps, retries, counters, msgs, errs, mayRun, pors, was, engine, distinct)
		if err != nil {
			return err
		}
		var claimed bool
		var camp *uuid.UUID
		var group *int16
		var closed *bool
		_, err = pgx.ForEachRow(rows, []any{&claimed, &camp, &group, &closed}, func() error {
			switch {
			case !claimed:
				return ErrNotOwner
			case camp == nil: // none of the totals exist
			case *closed:
				refused[totalsKey{*camp, *group}] = pipeline.ErrCampaignEnded
			default:
				delete(refused, totalsKey{*camp, *group})
			}
			return nil
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	for k, why := range refused {
		if errors.Is(why, errNoTotals) {
			logger.Error("card states not stored", zap.String("campaign_id", k.campaign.String()), zap.Int16("card_group", k.group), zap.Error(why))
		}
	}
	return refused, nil
}
