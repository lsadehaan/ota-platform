DROP TABLE IF EXISTS api_keys;
ALTER TABLE campaigns DROP COLUMN IF EXISTS summary, DROP COLUMN IF EXISTS template_params, DROP COLUMN IF EXISTS template_id;
ALTER TABLE campaigns RENAME COLUMN max_attempts TO max_retries;
ALTER TABLE campaigns ALTER COLUMN max_retries SET DEFAULT 3;
ALTER TABLE campaigns DROP CONSTRAINT IF EXISTS campaigns_campaign_type_check;
ALTER TABLE campaigns DROP CONSTRAINT IF EXISTS campaigns_status_check;
UPDATE campaigns SET status = 'pending' WHERE status IN ('draft', 'scheduled');
ALTER TABLE campaigns ALTER COLUMN status SET DEFAULT 'pending';
ALTER TABLE campaigns ADD CONSTRAINT campaigns_status_check
    CHECK (status IN ('pending','running','paused','completed','completed_with_errors','failed','aborted'));
ALTER TABLE profiles ADD COLUMN security_bytes_type TEXT NOT NULL DEFAULT 'WITH_LENGTHS_AND_UDHL';
DROP INDEX IF EXISTS idx_cards_imsi;
ALTER TABLE cards ADD CONSTRAINT cards_imsi_key UNIQUE (imsi);
DROP INDEX IF EXISTS idx_mh_id;
DROP INDEX IF EXISTS idx_mh_mt;
ALTER TABLE message_history DROP COLUMN IF EXISTS por, DROP COLUMN IF EXISTS deliver_report,
    DROP COLUMN IF EXISTS transport, DROP COLUMN IF EXISTS mo_id, DROP COLUMN IF EXISTS mt_id,
    DROP COLUMN IF EXISTS msisdn;
DROP TABLE IF EXISTS card_leases;
DROP INDEX IF EXISTS idx_ces_card_campaign_seq;
DROP VIEW IF EXISTS campaign_stats;
DROP VIEW IF EXISTS campaign_card_latest;
ALTER TABLE card_execution_states DROP COLUMN IF EXISTS por;
CREATE TABLE campaign_stats (
    campaign_id UUID PRIMARY KEY,
    total       BIGINT NOT NULL DEFAULT 0,
    pending     BIGINT NOT NULL DEFAULT 0,
    in_progress BIGINT NOT NULL DEFAULT 0,
    completed   BIGINT NOT NULL DEFAULT 0,
    failed      BIGINT NOT NULL DEFAULT 0,
    skipped     BIGINT NOT NULL DEFAULT 0
);
