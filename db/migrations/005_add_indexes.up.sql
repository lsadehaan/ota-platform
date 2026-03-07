-- SMPP message ID lookup for DLR correlation
CREATE INDEX IF NOT EXISTS idx_message_log_smpp_id ON message_log(smpp_message_id) WHERE smpp_message_id IS NOT NULL;

-- Counter-based MO correlation
CREATE INDEX IF NOT EXISTS idx_message_log_counter ON message_log(card_id, counter_hex, direction) WHERE counter_hex IS NOT NULL;

-- Campaign card status queries
CREATE INDEX IF NOT EXISTS idx_campaign_cards_status ON campaign_cards(campaign_id, status);

-- Card MSISDN lookup for MO routing
CREATE INDEX IF NOT EXISTS idx_cards_msisdn ON cards(msisdn);

-- Card status for profile-scoped queries
CREATE INDEX IF NOT EXISTS idx_cards_profile_status ON cards(profile_id, status);

-- Message log by campaign for monitoring
CREATE INDEX IF NOT EXISTS idx_message_log_campaign ON message_log(campaign_id, created_at DESC) WHERE campaign_id IS NOT NULL;

-- Message log by card for history
CREATE INDEX IF NOT EXISTS idx_message_log_card ON message_log(card_id, created_at DESC);
