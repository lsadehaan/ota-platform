package pgstore

import (
	"context"
	"fmt"

	"gorm.io/gorm"

	redispkg "ota-platform/internal/redis"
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

// FindMT returns the MT that was submitted with this SMSC message id, or nil.
func (s *GatewayCoordinationStore) FindMT(ctx context.Context, smppMsgID string) (*redispkg.SMPPMapping, error) {
	var rows []struct {
		ID         string `gorm:"column:id"`
		CampaignID string `gorm:"column:campaign_id"`
		CardID     string `gorm:"column:card_id"`
		MSISDN     string `gorm:"column:msisdn"`
	}
	err := s.db.WithContext(ctx).Raw(`
		SELECT id::text, COALESCE(campaign_id::text, '') AS campaign_id, card_id::text, COALESCE(msisdn, '') AS msisdn
		FROM message_history
		WHERE smpp_message_id = ? AND direction = 'MT'
		ORDER BY created_at DESC LIMIT 1`, smppMsgID).Scan(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("find MT by SMSC id: %w", err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	r := rows[0]
	return &redispkg.SMPPMapping{MsgID: r.ID, CampaignID: r.CampaignID, CardID: r.CardID, MSISDN: r.MSISDN}, nil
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
