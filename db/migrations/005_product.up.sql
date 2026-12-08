-- 005: product API and per-card execution.
--
-- * Campaign stats come from the latest state of each (campaign, card): a view,
--   so the numbers cannot drift and survive a restart unchanged.
-- * A card exchanges with one campaign at a time: card_leases holds the
--   campaign that currently owns each card; other campaigns queue.
-- * Message history keeps the decoded proof of receipt (PoR), the
--   SMS-DELIVER-REPORT from the delivery receipt, and links MT and MO.
-- * Scoped API keys; campaign template fields; IMSI is not unique (a card
--   can share an IMSI with another profile, e.g. multi-IMSI or lab copies).

DROP TABLE IF EXISTS campaign_stats;

-- The decoded PoR that decided a state (final states after a PoR). It is written
-- with the state, so a card is never final without its PoR.
ALTER TABLE card_execution_states ADD COLUMN por JSONB;

-- Latest state per (campaign, card); used by the stats view and queries.
CREATE VIEW campaign_card_latest AS
SELECT DISTINCT ON (campaign_id, card_id)
       campaign_id, card_id, status, current_step, retry_count, last_msg_id,
       last_smpp_id, last_error, transition_seq, updated_at, por
FROM card_execution_states
ORDER BY campaign_id, card_id, transition_seq DESC;

CREATE VIEW campaign_stats AS
SELECT campaign_id,
       count(*)                                                                 AS total,
       count(*) FILTER (WHERE status IN ('pending', 'activating'))              AS pending,
       count(*) FILTER (WHERE status = 'queued')                                AS queued,
       count(*) FILTER (WHERE status IN ('in_progress', 'awaiting_dlr', 'awaiting_mo')) AS in_progress,
       count(*) FILTER (WHERE status = 'completed')                             AS completed,
       count(*) FILTER (WHERE status = 'failed')                                AS failed,
       count(*) FILTER (WHERE status = 'skipped')                               AS skipped
FROM campaign_card_latest
GROUP BY campaign_id;

CREATE INDEX IF NOT EXISTS idx_ces_card_campaign_seq ON card_execution_states (card_id, campaign_id, transition_seq DESC);

CREATE TABLE card_leases (
    card_id     UUID PRIMARY KEY REFERENCES cards(id) ON DELETE CASCADE,
    campaign_id UUID NOT NULL REFERENCES campaigns(id) ON DELETE CASCADE,
    acquired_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX idx_card_leases_campaign ON card_leases (campaign_id);

ALTER TABLE message_history
    ADD COLUMN msisdn         TEXT,
    ADD COLUMN mt_id          UUID,   -- MO row: the MT it answers
    ADD COLUMN mo_id          UUID,   -- MT row: the MO (or delivery report) that carried the PoR
    ADD COLUMN transport      TEXT,   -- PoR transport: deliver_report | mo_sms
    ADD COLUMN deliver_report BYTEA,  -- SMS-DELIVER-REPORT TPDU from the receipt (SMPP TLV 0x1400)
    ADD COLUMN por            JSONB;  -- decoded PoR
CREATE INDEX IF NOT EXISTS idx_mh_mt ON message_history (mt_id) WHERE mt_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_mh_id ON message_history (id);

ALTER TABLE cards DROP CONSTRAINT IF EXISTS cards_imsi_key;
CREATE INDEX IF NOT EXISTS idx_cards_imsi ON cards (imsi);

ALTER TABLE profiles DROP COLUMN IF EXISTS security_bytes_type;

ALTER TABLE campaigns DROP CONSTRAINT IF EXISTS campaigns_status_check;
ALTER TABLE campaigns DROP CONSTRAINT IF EXISTS campaigns_campaign_type_check;
UPDATE campaigns SET status = 'draft' WHERE status = 'pending';
ALTER TABLE campaigns ALTER COLUMN status SET DEFAULT 'draft';
ALTER TABLE campaigns ADD CONSTRAINT campaigns_status_check
    CHECK (status IN ('draft', 'scheduled', 'running', 'paused', 'completed', 'completed_with_errors', 'failed', 'aborted'));
UPDATE campaigns SET campaign_type = 'script' WHERE campaign_type NOT IN ('rfm', 'script', 'ram');
ALTER TABLE campaigns ADD CONSTRAINT campaigns_campaign_type_check
    CHECK (campaign_type IN ('rfm', 'script', 'ram'));
ALTER TABLE campaigns RENAME COLUMN max_retries TO max_attempts;
ALTER TABLE campaigns ALTER COLUMN max_attempts SET DEFAULT 1;
ALTER TABLE campaigns
    ADD COLUMN template_id     TEXT,
    ADD COLUMN template_params JSONB,
    ADD COLUMN summary         TEXT NOT NULL DEFAULT '';

CREATE TABLE api_keys (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name         TEXT NOT NULL UNIQUE,
    prefix       TEXT NOT NULL,
    key_hash     BYTEA NOT NULL UNIQUE,  -- SHA-256 of the key
    scope        TEXT NOT NULL CHECK (scope IN ('read', 'operate', 'admin')),
    created_by   TEXT,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_used_at TIMESTAMPTZ,
    revoked_at   TIMESTAMPTZ
);
