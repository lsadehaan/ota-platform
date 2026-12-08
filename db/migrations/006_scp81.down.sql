CREATE OR REPLACE VIEW campaign_stats AS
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
DELETE FROM campaigns WHERE campaign_type = 'scp81';
ALTER TABLE campaigns DROP CONSTRAINT IF EXISTS campaigns_campaign_type_check;
ALTER TABLE campaigns ADD CONSTRAINT campaigns_campaign_type_check
    CHECK (campaign_type IN ('rfm', 'script', 'ram'));
DROP TABLE IF EXISTS scp81_sessions;
DROP TABLE IF EXISTS scp81_identities;
DROP TABLE IF EXISTS scp81_group_endpoints;
DROP TABLE IF EXISTS scp81_cards;
DROP TABLE IF EXISTS card_keys;
