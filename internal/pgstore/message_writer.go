package pgstore

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"ota-platform/internal/msgid"
	"ota-platform/internal/pipeline"
)

// MessageWriterConfig holds tuning parameters for the batched message writer.
type MessageWriterConfig struct {
	MaxBatch      int
	FlushInterval time.Duration
}

// maxMessageAttempts is how often a batch of message events is tried before it
// is given up: the message log must not stop the campaigns.
const maxMessageAttempts = 5

// waitedGap is the least time between two batches of a writer for events that
// wait. An insert of a few rows costs Postgres nearly as much as one of
// hundreds, and under load the answers of many cards share it.
const waitedGap = 100 * time.Millisecond

// RunMessageWriter appends the message events from ch to message_events, in
// batches: when cfg.MaxBatch is reached, at every cfg.FlushInterval, and when
// an event waits for its commit (Done set) at once or waitedGap after the last
// batch.
func RunMessageWriter(ctx context.Context, ch <-chan pipeline.MessageEvent, database *gorm.DB, cfg MessageWriterConfig, logger *zap.Logger) {
	meter := otel.Meter("ota-engine")
	rowsWritten, _ := meter.Int64Counter("ota.msg_writer.rows_written",
		metric.WithDescription("message_events rows written"))
	flushDuration, _ := meter.Float64Histogram("ota.msg_writer.flush_duration_ms",
		metric.WithDescription("Duration of message writer flush in ms"))
	batchSizeHist, _ := meter.Float64Histogram("ota.msg_writer.batch_size",
		metric.WithDescription("Number of rows per flush"))
	writeFailures, _ := meter.Int64Counter("ota.msg_writer.write_failures",
		metric.WithDescription("Failed message_events batch writes"))
	rowsLost, _ := meter.Int64Counter("ota.msg_writer.rows_lost",
		metric.WithDescription("Message events given up after repeated write failures"))

	batch := make([]pipeline.MessageEvent, 0, cfg.MaxBatch)
	attempts := 0
	ticker := time.NewTicker(cfg.FlushInterval)
	defer ticker.Stop()
	var last time.Time          // the start of the last batch
	var waited <-chan time.Time // set while an event waits: when to write

	flush := func() {
		waited = nil
		if len(batch) == 0 {
			return
		}
		start := time.Now()
		last = start
		err := insertMessageEvents(ctx, database, batch, logger)
		if err == nil {
			flushDuration.Record(ctx, float64(time.Since(start).Microseconds())/1000)
			batchSizeHist.Record(ctx, float64(len(batch)))
			rowsWritten.Add(ctx, int64(len(batch)))
			attempts = 0
		} else {
			attempts++
			writeFailures.Add(context.Background(), 1)
			logger.Error("message events not stored", zap.Error(err), zap.Int("events", len(batch)), zap.Int("attempt", attempts))
		}
		// Who waits gets the answer now. The other events of a failed batch are
		// tried again a few times.
		keep := batch[:0]
		for _, ev := range batch {
			if ev.Done != nil {
				ev.Done <- err
			} else if err != nil && attempts < maxMessageAttempts {
				keep = append(keep, ev)
			}
		}
		if attempts >= maxMessageAttempts {
			logger.Error("message events lost: they could not be stored", zap.Error(err), zap.Int("events", len(batch)))
			rowsLost.Add(context.Background(), int64(len(batch)))
			attempts = 0
		}
		clear(batch[len(keep):])
		batch = keep
	}

	// takeQueued adds what is already queued, without waiting.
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
		// A batch that failed waits for the ticker, and takes no more than one
		// batch along.
		in := ch
		if len(batch) >= cfg.MaxBatch {
			in = nil
		}
		select {
		case ev, ok := <-in:
			if !ok {
				flush()
				return
			}
			batch = append(batch, ev)
			if len(batch) >= cfg.MaxBatch {
				flush()
			} else if ev.Done != nil && waited == nil {
				waited = time.After(time.Until(last.Add(waitedGap)))
			}
		case <-waited:
			takeQueued()
			flush()
		case <-ticker.C:
			flush()
		case <-ctx.Done():
			// Shutdown: write what is still queued, with a context that is not
			// cancelled yet.
			flushCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			ctx = flushCtx
			for {
				takeQueued()
				if len(batch) == 0 {
					return
				}
				flush()
			}
		}
	}
}

// insertMessageEvents adds the events that are not stored yet.
func insertMessageEvents(ctx context.Context, database *gorm.DB, events []pipeline.MessageEvent, logger *zap.Logger) error {
	n := len(events)
	var (
		ids, cards                                            = make([]uuid.UUID, 0, n), make([]uuid.UUID, 0, n)
		sentAt, at                                            = make([]time.Time, 0, n), make([]time.Time, 0, n)
		kinds, part                                           = make([]int16, 0, n), make([]int16, 0, n)
		campaigns, mts, mos                                   = make([]*uuid.UUID, 0, n), make([]*uuid.UUID, 0, n), make([]*uuid.UUID, 0, n)
		direction, msisdn, counter, transport, status, errors = texts(n), texts(n), texts(n), texts(n), texts(n), texts(n)
		smscID, dlr, node, por                                = texts(n), texts(n), texts(n), texts(n)
		raw, secured, report                                  = make([][]byte, 0, n), make([][]byte, 0, n), make([][]byte, 0, n)
		parts                                                 = make([]*int16, 0, n)
	)
	for i := range events {
		ev := &events[i]
		if ev.MessageID == "" {
			continue // a Bus.Drain
		}
		id, err := uuid.Parse(ev.MessageID)
		card, cardErr := uuid.Parse(ev.CardID)
		if err != nil || cardErr != nil {
			logger.Error("message event without a message or card id", zap.String("msg_id", ev.MessageID), zap.String("card_id", ev.CardID))
			continue
		}
		var porJSON *string
		if ev.PoR != nil {
			b, err := json.Marshal(ev.PoR)
			if err != nil {
				return fmt.Errorf("marshal PoR: %w", err)
			}
			s := string(b)
			porJSON = &s
		}
		ids, cards = append(ids, id), append(cards, card)
		sentAt, at = append(sentAt, msgid.Time(id)), append(at, ev.At)
		kinds, part = append(kinds, ev.Event), append(part, ev.Part)
		campaigns, mts, mos = append(campaigns, optionalID(ev.CampaignID)), append(mts, optionalID(ev.MTID)), append(mos, optionalID(ev.MOID))
		direction, msisdn = append(direction, optional(ev.Direction)), append(msisdn, optional(ev.MSISDN))
		counter, transport = append(counter, optional(ev.CounterHex)), append(transport, optional(ev.Transport))
		status, errors = append(status, optional(ev.Status)), append(errors, ev.Error)
		smscID, dlr = append(smscID, optional(ev.SMPPMessageID)), append(dlr, optional(ev.DLRStatus))
		node, por = append(node, optional(ev.ServingNode)), append(por, porJSON)
		raw, secured, report = append(raw, ev.RawPayload), append(secured, ev.SecuredPayload), append(report, ev.DeliverReport)
		var p *int16
		if ev.Parts > 0 {
			p = &ev.Parts
		}
		parts = append(parts, p)
	}
	if len(ids) == 0 {
		return nil
	}
	return withPgx(ctx, database, func(conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, `
			INSERT INTO message_events (message_id, sent_at, event_at, event, part, card_id, campaign_id, direction, msisdn,
				counter_hex, raw_payload, secured_payload, mt_id, transport, status, error_code, smpp_message_id, parts,
				dlr_status, deliver_report, serving_node, mo_id, por)
			SELECT * FROM unnest($1::uuid[], $2::timestamptz[], $3::timestamptz[], $4::smallint[], $5::smallint[], $6::uuid[],
				$7::uuid[], $8::text[], $9::text[], $10::text[], $11::bytea[], $12::bytea[], $13::uuid[], $14::text[], $15::text[],
				$16::text[], $17::text[], $18::smallint[], $19::text[], $20::bytea[], $21::text[], $22::uuid[], $23::jsonb[])
			ON CONFLICT DO NOTHING`,
			ids, sentAt, at, kinds, part, cards, campaigns, direction, msisdn, counter, raw, secured, mts, transport, status,
			errors, smscID, parts, dlr, report, node, mos, por)
		return err
	})
}

func texts(n int) []*string { return make([]*string, 0, n) }

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func optionalID(s string) *uuid.UUID {
	id, err := uuid.Parse(s)
	if err != nil {
		return nil
	}
	return &id
}
