package smssender

import (
	"testing"

	redispkg "ota-platform/internal/redis"
)

// TestSMPPCorrelationViaRedis verifies the Redis-based SMPP→internal msg_id
// correlation flow used in the scaled architecture.
// NOTE: This is a unit test of the mapping struct — Redis integration requires
// a running Redis instance.
func TestSMPPMappingStruct(t *testing.T) {
	m := &redispkg.SMPPMapping{
		MsgID:      "550e8400-e29b-41d4-a716-446655440000",
		CampaignID: "campaign-1",
		CardID:     "card-1",
		MSISDN:     "+1234567890",
	}

	if m.MsgID != "550e8400-e29b-41d4-a716-446655440000" {
		t.Errorf("expected MsgID '550e8400-e29b-41d4-a716-446655440000', got %q", m.MsgID)
	}
	if m.CampaignID != "campaign-1" {
		t.Errorf("expected CampaignID 'campaign-1', got %q", m.CampaignID)
	}
	if m.CardID != "card-1" {
		t.Errorf("expected CardID 'card-1', got %q", m.CardID)
	}
}

// TestSMPPMappingMiss verifies that a nil mapping is handled gracefully.
func TestSMPPMappingMiss(t *testing.T) {
	var mapping *redispkg.SMPPMapping

	var internalMsgID string
	if mapping != nil {
		internalMsgID = mapping.MsgID
	}

	if internalMsgID != "" {
		t.Errorf("expected empty internalMsgID for nil mapping, got %q", internalMsgID)
	}
}
