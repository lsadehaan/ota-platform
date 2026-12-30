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

// GatewayCoordinationStore answers the gateway's two durable lookups: which
// MT an SMSC message id belongs to, and which campaign currently holds a card.
type GatewayCoordinationStore struct {
	db *gorm.DB
}

// NewGatewayCoordinationStore creates a GatewayCoordinationStore.
func NewGatewayCoordinationStore(database *gorm.DB) *GatewayCoordinationStore {
	return &GatewayCoordinationStore{db: database}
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

// ActiveCampaign returns the campaign holding the card's lease, or "".
func (s *GatewayCoordinationStore) ActiveCampaign(ctx context.Context, cardID string) (string, error) {
	var ids []string
	if err := s.db.WithContext(ctx).Raw(
		`SELECT campaign_id::text FROM card_leases WHERE card_id = ?`, cardID).Scan(&ids).Error; err != nil {
		return "", fmt.Errorf("card lease: %w", err)
	}
	if len(ids) == 0 {
		return "", nil
	}
	return ids[0], nil
}
