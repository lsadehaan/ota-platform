package pgstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"strings"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"ota-platform/internal/pipeline"
)

// MessageWriterConfig holds tuning parameters for the batched message writer.
type MessageWriterConfig struct {
	MaxBatch      int
	FlushInterval time.Duration
}

// RunMessageWriter consumes MessageLogAction events from the channel and
// batch-writes them into the message_history table.
func RunMessageWriter(ctx context.Context, ch <-chan pipeline.MessageLogAction, database *gorm.DB, cfg MessageWriterConfig, logger *zap.Logger) {
	meter := otel.Meter("ota-engine")
	rowsWritten, _ := meter.Int64Counter("ota.msg_writer.rows_written",
		metric.WithDescription("Total message_history rows written"))
	rowsUpdated, _ := meter.Int64Counter("ota.msg_writer.rows_updated",
		metric.WithDescription("Total message_history rows updated"))
	flushDuration, _ := meter.Float64Histogram("ota.msg_writer.flush_duration_ms",
		metric.WithDescription("Duration of message writer flush in ms"))
	batchSizeHist, _ := meter.Float64Histogram("ota.msg_writer.batch_size",
		metric.WithDescription("Number of rows per flush"))
	writeFailures, _ := meter.Int64Counter("ota.msg_writer.write_failures",
		metric.WithDescription("Failed message_history batch writes"))
	rowsLost, _ := meter.Int64Counter("ota.msg_writer.rows_lost",
		metric.WithDescription("Messages given up after repeated write failures"))

	// Separate creates and updates for efficient batching.
	creates := make(map[string]*msgWriterRow, cfg.MaxBatch)
	updates := make(map[string]map[string]interface{}, cfg.MaxBatch)
	const maxUpdateAttempts = 5
	updateAttempts := make(map[string]int)
	// Creates that could not be stored are kept for a few flushes as well.
	const maxCreateAttempts = 5
	createAttempts := 0
	// Actions waiting for their commit (Done set), answered after the flush.
	type waiter struct {
		id   string
		done chan<- error
	}
	var waiting []waiter

	ticker := time.NewTicker(cfg.FlushInterval)
	defer ticker.Stop()

	flush := func() {
		var createErr error
		failed := map[string]error{}
		missing := map[string]bool{}
		if len(creates) > 0 {
			n := len(creates)
			start := time.Now()
			if createErr = flushMessageCreates(ctx, database, creates, logger); createErr != nil {
				createAttempts++
				logger.Error("message create batch failed", zap.Error(createErr), zap.Int("batch_size", n), zap.Int("attempt", createAttempts))
				if writeFailures != nil {
					writeFailures.Add(context.Background(), 1)
				}
			} else {
				createAttempts = 0
				elapsed := float64(time.Since(start).Microseconds()) / 1000.0
				if flushDuration != nil {
					flushDuration.Record(ctx, elapsed)
				}
				if batchSizeHist != nil {
					batchSizeHist.Record(ctx, float64(n))
				}
				if rowsWritten != nil {
					rowsWritten.Add(ctx, int64(n))
				}
			}
			if createErr == nil {
				clear(creates)
			} else {
				// Who waits for a create gets the error and decides; the other
				// rows are tried again.
				for _, w := range waiting {
					if _, ok := creates[w.id]; ok {
						failed[w.id] = createErr
						delete(creates, w.id)
					}
				}
				if createAttempts >= maxCreateAttempts {
					logger.Error("messages lost: they could not be stored", zap.Error(createErr), zap.Int("messages", len(creates)))
					if rowsLost != nil {
						rowsLost.Add(context.Background(), int64(len(creates)))
					}
					clear(creates)
					createAttempts = 0
				}
			}
		}
		if len(updates) > 0 {
			n := len(updates)
			start := time.Now()
			unmatched, updateFailed := flushMessageUpdates(ctx, database, updates, logger)
			for id, err := range updateFailed {
				failed[id] = err
			}
			elapsed := float64(time.Since(start).Microseconds()) / 1000.0
			if flushDuration != nil {
				flushDuration.Record(ctx, elapsed)
			}
			if rowsUpdated != nil {
				rowsUpdated.Add(ctx, int64(n-len(unmatched)-len(updateFailed)))
			}
			for k := range updates {
				if _, retry := unmatched[k]; !retry {
					delete(updateAttempts, k)
				}
				delete(updates, k)
			}
			// An update can reach the writer before the create of its row
			// (the PoR often arrives within milliseconds of the MT send, on
			// another goroutine) and a flush can fall in between. Keep such
			// updates for a few flushes instead of dropping them.
			for id, fields := range unmatched {
				missing[id] = true
				updateAttempts[id]++
				if updateAttempts[id] >= maxUpdateAttempts {
					logger.Warn("dropping message update: row not found", zap.String("id", id))
					delete(updateAttempts, id)
					continue
				}
				updates[id] = fields
			}
		}
		for _, w := range waiting {
			err := failed[w.id]
			if err == nil && missing[w.id] {
				err = errMessageRowMissing
			}
			w.done <- err
		}
		clear(waiting)
		waiting = waiting[:0]
	}

	// add takes an action into the pending creates and updates.
	add := func(action pipeline.MessageLogAction) {
		switch action.Action {
		case "create":
			if action.Log == nil {
				break
			}
			row, err := convertLogEntry(action.Log)
			if err != nil {
				logger.Warn("skip message create: conversion error", zap.Error(err))
				if action.Done != nil {
					action.Done <- err
				}
				return
			}
			// If an update is already pending for this ID, merge it into the create.
			if pending, ok := updates[action.Log.ID]; ok {
				applyUpdatesToRow(row, pending)
				delete(updates, action.Log.ID)
				delete(updateAttempts, action.Log.ID)
			}
			creates[action.Log.ID] = row
			if action.Done != nil {
				waiting = append(waiting, waiter{action.Log.ID, action.Done})
			}
			return
		case "update":
			if action.ID == "" || len(action.Updates) == 0 {
				break
			}
			// If create is pending, merge update into create.
			if create, ok := creates[action.ID]; ok {
				applyUpdatesToRow(create, action.Updates)
			} else {
				existing, ok := updates[action.ID]
				if !ok {
					existing = make(map[string]interface{})
				}
				for k, v := range action.Updates {
					existing[k] = v
				}
				updates[action.ID] = existing
			}
			if action.Done != nil {
				waiting = append(waiting, waiter{action.ID, action.Done})
			}
			return
		}
		if action.Done != nil {
			action.Done <- nil // nothing to write
		}
	}

	// takeQueued adds what is already queued, without waiting.
	takeQueued := func() {
		for len(creates) < cfg.MaxBatch && len(updates) < cfg.MaxBatch {
			select {
			case action, ok := <-ch:
				if !ok {
					return
				}
				add(action)
			default:
				return
			}
		}
	}

	for {
		select {
		case action, ok := <-ch:
			if !ok {
				flush()
				return
			}
			add(action)
			if len(waiting) > 0 {
				// Someone waits for the commit: write now, with what else
				// is queued (group commit).
				takeQueued()
				flush()
			} else if len(creates) >= cfg.MaxBatch || len(updates) >= cfg.MaxBatch {
				flush()
			}
		case <-ticker.C:
			flush()
		case <-ctx.Done():
			// Shutdown: take what is still queued, then write it with a
			// fresh context (ctx is cancelled and would fail every query).
			flushCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			ctx = flushCtx
			for {
				takeQueued()
				flush()
				if len(ch) == 0 && len(creates) == 0 {
					break
				}
			}
			cancel()
			return
		}
	}
}

// errMessageRowMissing answers a durable update whose row is not stored yet:
// the update is kept and tried again at the next flushes.
var errMessageRowMissing = errors.New("message row not stored yet")

// msgWriterRow holds the parsed values ready for INSERT.
type msgWriterRow struct {
	ID             uuid.UUID
	CampaignID     *uuid.UUID
	CardID         uuid.UUID
	Direction      string
	Status         string
	RawPayload     []byte
	SecuredPayload []byte
	CounterHex     *string
	SMPPMessageID  *string
	DLRStatus      *string
	PORStatusCode  *int16
	PORData        []byte
	ErrorCode      *string
	MSISDN         *string
	MTID           *uuid.UUID
	MOID           *uuid.UUID
	Transport      *string
	DeliverReport  []byte
	ServingNode    *string
	PoR            []byte // JSON
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// convertLogEntry converts a MessageLogEntry from the message log channel to a messageHistoryRow.
func convertLogEntry(entry *pipeline.MessageLogEntry) (*msgWriterRow, error) {
	id, err := uuid.Parse(entry.ID)
	if err != nil {
		return nil, fmt.Errorf("parse id %s: %w", entry.ID, err)
	}
	cardID, err := uuid.Parse(entry.CardID)
	if err != nil {
		return nil, fmt.Errorf("parse card_id %s: %w", entry.CardID, err)
	}

	row := &msgWriterRow{
		ID:        id,
		CardID:    cardID,
		Direction: entry.Direction,
		Status:    entry.Status,
	}

	if entry.CampaignID != "" {
		cid, err := uuid.Parse(entry.CampaignID)
		if err != nil {
			return nil, fmt.Errorf("parse campaign_id %s: %w", entry.CampaignID, err)
		}
		row.CampaignID = &cid
	}

	if !entry.CreatedAt.IsZero() {
		row.CreatedAt = entry.CreatedAt.UTC()
	} else {
		row.CreatedAt = time.Now().UTC()
	}
	if !entry.UpdatedAt.IsZero() {
		row.UpdatedAt = entry.UpdatedAt.UTC()
	} else {
		row.UpdatedAt = row.CreatedAt
	}

	row.RawPayload = entry.RawPayload
	row.SecuredPayload = entry.SecuredPayload
	if entry.CounterHex != "" {
		row.CounterHex = &entry.CounterHex
	}
	if entry.SMPPMessageID != "" {
		row.SMPPMessageID = &entry.SMPPMessageID
	}
	if entry.MSISDN != "" {
		row.MSISDN = &entry.MSISDN
	}
	if entry.MTID != "" {
		if mt, err := uuid.Parse(entry.MTID); err == nil {
			row.MTID = &mt
		}
	}
	if entry.Transport != "" {
		row.Transport = &entry.Transport
	}
	if entry.ErrorCode != "" {
		row.ErrorCode = &entry.ErrorCode
	}
	row.DeliverReport = entry.DeliverReport
	if entry.PoR != nil {
		b, err := json.Marshal(entry.PoR)
		if err != nil {
			return nil, fmt.Errorf("marshal por: %w", err)
		}
		row.PoR = b
		code := int16(entry.PoR.StatusCode)
		row.PORStatusCode = &code
	}

	return row, nil
}

// flushMessageCreates appends the rows to the message_history hypertable.
func flushMessageCreates(ctx context.Context, database *gorm.DB, rows map[string]*msgWriterRow, logger *zap.Logger) error {
	if len(rows) == 0 {
		return nil
	}

	columns := []string{
		"id", "campaign_id", "card_id", "direction", "status",
		"raw_payload", "secured_payload", "counter_hex", "smpp_message_id",
		"dlr_status", "por_status_code", "por_data",
		"error_code", "msisdn", "mt_id", "mo_id", "transport", "deliver_report", "serving_node", "por",
		"created_at", "updated_at",
	}

	copyRows := make([][]interface{}, 0, len(rows))
	for _, row := range rows {
		copyRows = append(copyRows, row.values())
	}

	err := copyRowsInto(ctx, database, "message_history", columns, copyRows)
	if isDuplicateKey(err) {
		// Rows stored before a crash and written again: COPY cannot skip
		// them, INSERT can.
		logger.Info("messages already stored, writing the rest", zap.Error(err))
		return insertNewMessages(ctx, database, rows)
	}
	return err
}

// insertNewMessages inserts the rows that are not stored yet. Chunks rows to
// stay under PostgreSQL's 65,535 bind parameter limit.
func insertNewMessages(ctx context.Context, database *gorm.DB, rows map[string]*msgWriterRow) error {
	const cols = 22
	const maxRows = 65535 / cols

	// Collect into a slice for chunking.
	allRows := make([]*msgWriterRow, 0, len(rows))
	for _, row := range rows {
		allRows = append(allRows, row)
	}

	for start := 0; start < len(allRows); start += maxRows {
		end := start + maxRows
		if end > len(allRows) {
			end = len(allRows)
		}
		chunk := allRows[start:end]

		placeholders := make([]string, 0, len(chunk))
		args := make([]interface{}, 0, len(chunk)*cols)
		for i, row := range chunk {
			base := i * cols
			ph := make([]string, cols)
			for j := range ph {
				ph[j] = fmt.Sprintf("$%d", base+j+1)
			}
			placeholders = append(placeholders, "("+strings.Join(ph, ",")+")")
			args = append(args, row.values()...)
		}

		sql := fmt.Sprintf(`INSERT INTO message_history
			(id, campaign_id, card_id, direction, status,
			 raw_payload, secured_payload, counter_hex, smpp_message_id,
			 dlr_status, por_status_code, por_data,
			 error_code, msisdn, mt_id, mo_id, transport, deliver_report, serving_node, por,
			 created_at, updated_at)
			VALUES %s
			ON CONFLICT (id, created_at) DO NOTHING`, strings.Join(placeholders, ","))

		if err := database.WithContext(ctx).Exec(sql, args...).Error; err != nil {
			return err
		}
	}
	return nil
}

// flushMessageUpdates applies batched updates to message_history rows.
// Updates are executed individually (not in a single transaction) because
// TimescaleDB hypertable updates can fail for individual rows (e.g., row not
// yet inserted by another writer), and we don't want one failure to abort all.
//
// It returns the updates that matched no row (the create has not been written
// yet), so that the caller can retry them, and those that failed.
func flushMessageUpdates(ctx context.Context, database *gorm.DB, updates map[string]map[string]interface{}, logger *zap.Logger) (unmatched map[string]map[string]interface{}, failed map[string]error) {
	unmatched = make(map[string]map[string]interface{})
	failed = make(map[string]error)
	if len(updates) == 0 {
		return unmatched, failed
	}

	// Allowed update columns (prevent arbitrary column writes).
	allowed := map[string]bool{
		"status": true, "smpp_message_id": true, "dlr_status": true,
		"counter_hex": true, "por_status_code": true, "por_data": true,
		"error_code": true, "updated_at": true,
		"mo_id": true, "transport": true, "deliver_report": true, "serving_node": true, "por": true,
	}

	for idStr, fields := range updates {
		id, err := uuid.Parse(idStr)
		if err != nil {
			logger.Warn("skip message update: bad id", zap.String("id", idStr))
			failed[idStr] = err
			continue
		}

		filtered := make(map[string]interface{})
		for k, v := range fields {
			if allowed[k] {
				filtered[k] = v
			}
		}
		if len(filtered) == 0 {
			continue
		}
		if v, ok := filtered["por"].(*pipeline.PoR); ok {
			b, err := json.Marshal(v)
			if err != nil {
				failed[idStr] = err
				continue
			}
			filtered["por"] = string(b)
			filtered["por_status_code"] = int16(v.StatusCode)
		}
		if _, ok := filtered["updated_at"]; !ok {
			filtered["updated_at"] = time.Now().UTC()
		}

		res := database.WithContext(ctx).
			Table("message_history").
			Where("id = ?", id).
			Updates(filtered)
		if res.Error != nil {
			logger.Warn("message_history update failed", zap.String("id", idStr), zap.Error(res.Error))
			failed[idStr] = res.Error
		} else if res.RowsAffected == 0 {
			unmatched[idStr] = fields
		}
	}
	return unmatched, failed
}

// values returns the row in the column order used by the COPY and INSERT paths.
func (row *msgWriterRow) values() []interface{} {
	var counterHex, smppMsgID, dlrStatus, porStatus interface{}
	if row.CounterHex != nil {
		counterHex = *row.CounterHex
	}
	if row.SMPPMessageID != nil {
		smppMsgID = *row.SMPPMessageID
	}
	if row.DLRStatus != nil {
		dlrStatus = *row.DLRStatus
	}
	if row.PORStatusCode != nil {
		porStatus = *row.PORStatusCode
	}
	var errorCode, msisdn, transport, servingNode, por interface{}
	if row.ErrorCode != nil {
		errorCode = *row.ErrorCode
	}
	if row.MSISDN != nil {
		msisdn = *row.MSISDN
	}
	if row.Transport != nil {
		transport = *row.Transport
	}
	if row.ServingNode != nil {
		servingNode = *row.ServingNode
	}
	if row.PoR != nil {
		por = string(row.PoR)
	}
	return []interface{}{
		row.ID, row.CampaignID, row.CardID, row.Direction, row.Status,
		row.RawPayload, row.SecuredPayload, counterHex, smppMsgID,
		dlrStatus, porStatus, row.PORData,
		errorCode, msisdn, row.MTID, row.MOID, transport, row.DeliverReport, servingNode, por,
		row.CreatedAt, row.UpdatedAt,
	}
}

// applyUpdatesToRow merges update fields into a pending create row. It must
// cover every column an update can set: a PoR or DLR often arrives within the
// same flush window as the MT create it updates.
func applyUpdatesToRow(row *msgWriterRow, updates map[string]interface{}) {
	if v, ok := updates["status"].(string); ok {
		row.Status = v
	}
	if v, ok := updates["smpp_message_id"].(string); ok {
		row.SMPPMessageID = &v
	}
	if v, ok := updates["counter_hex"].(string); ok {
		row.CounterHex = &v
	}
	if v, ok := updates["dlr_status"].(string); ok && v != "" {
		row.DLRStatus = &v
	}
	if v, ok := updates["por_status_code"].(int16); ok {
		row.PORStatusCode = &v
	}
	if v, ok := updates["por_data"].([]byte); ok {
		row.PORData = v
	}
	if v, ok := updates["error_code"].(string); ok && v != "" {
		row.ErrorCode = &v
	}
	if v, ok := updates["transport"].(string); ok && v != "" {
		row.Transport = &v
	}
	if v, ok := updates["deliver_report"].([]byte); ok {
		row.DeliverReport = v
	}
	if v, ok := updates["serving_node"].(string); ok && v != "" {
		row.ServingNode = &v
	}
	if v, ok := updates["mo_id"].(string); ok && v != "" {
		if id, err := uuid.Parse(v); err == nil {
			row.MOID = &id
		}
	}
	if v, ok := updates["por"].(*pipeline.PoR); ok && v != nil {
		if b, err := json.Marshal(v); err == nil {
			row.PoR = b
			code := int16(v.StatusCode)
			row.PORStatusCode = &code
		}
	}
}
