package pgstore

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"ota-platform/internal/execstate"
	"ota-platform/internal/msgid"
	"ota-platform/internal/pipeline"
)

// GatewayCoordinationStore answers the gateway's lookups in the message log,
// and which campaign a card is busy in.
type GatewayCoordinationStore struct {
	db *gorm.DB
	*Owner
}

// NewGatewayCoordinationStore creates a GatewayCoordinationStore.
func NewGatewayCoordinationStore(database *gorm.DB, owner *Owner) *GatewayCoordinationStore {
	return &GatewayCoordinationStore{db: database, Owner: owner}
}

// FindMT returns the message of the last execstate.MessageLife that was
// submitted with this SMSC message id, or nil.
func (s *GatewayCoordinationStore) FindMT(ctx context.Context, smppMsgID string) (*execstate.SMPPMapping, error) {
	var rows []execstate.SMPPMapping
	err := s.db.WithContext(ctx).Raw(`
		SELECT message_id::text AS msg_id, COALESCE(campaign_id::text, '') AS campaign_id, card_id::text, part, parts
		FROM message_events
		WHERE smpp_message_id = ? AND sent_at >= ?
		ORDER BY sent_at DESC LIMIT 1`, smppMsgID, time.Now().Add(-execstate.MessageLife)).Scan(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("find MT by SMSC id: %w", err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return &rows[0], nil
}

// Outstanding returns the SMSC's ids of the message's SMS that have no receipt.
func (s *GatewayCoordinationStore) Outstanding(ctx context.Context, msgID string) ([]string, error) {
	id, err := uuid.Parse(msgID)
	if err != nil {
		return nil, fmt.Errorf("message id: %w", err)
	}
	var ids []string
	if err := s.db.WithContext(ctx).Raw(`
		SELECT a.smpp_message_id FROM message_events a
		WHERE a.message_id = ? AND a.sent_at = ? AND a.event = ? AND a.smpp_message_id IS NOT NULL
		AND NOT EXISTS (SELECT 1 FROM message_events r WHERE r.message_id = a.message_id AND r.sent_at = a.sent_at AND r.event = ? AND r.part = a.part)`,
		id, msgid.Time(id), pipeline.EventAccepted, pipeline.EventPartReceipt).Scan(&ids).Error; err != nil {
		return nil, fmt.Errorf("SMSC ids of the message: %w", err)
	}
	return ids, nil
}

// PartReceipts returns the receipts stored for the parts of a message.
func (s *GatewayCoordinationStore) PartReceipts(ctx context.Context, msgID string) ([]execstate.PartReceipt, error) {
	id, err := uuid.Parse(msgID)
	if err != nil {
		return nil, fmt.Errorf("message id: %w", err)
	}
	var rows []execstate.PartReceipt
	if err := s.db.WithContext(ctx).Raw(`
		SELECT part, dlr_status AS status, COALESCE(error_code, '') AS error_code FROM message_events
		WHERE message_id = ? AND sent_at = ? AND event = ? ORDER BY event_at`,
		id, msgid.Time(id), pipeline.EventPartReceipt).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("receipts of the parts: %w", err)
	}
	return rows, nil
}
