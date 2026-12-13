DELETE FROM campaigns WHERE campaign_type = 'key_rotation';
ALTER TABLE campaigns DROP CONSTRAINT IF EXISTS campaigns_campaign_type_check;
ALTER TABLE campaigns ADD CONSTRAINT campaigns_campaign_type_check
    CHECK (campaign_type IN ('rfm', 'script', 'ram', 'scp81'));
ALTER TABLE campaigns DROP COLUMN IF EXISTS approved_at;
ALTER TABLE campaigns DROP COLUMN IF EXISTS approved_by;
ALTER TABLE campaigns DROP COLUMN IF EXISTS send_window;
ALTER TABLE smsc_link DROP COLUMN IF EXISTS rate_cap_sms_per_sec;
DROP TABLE IF EXISTS engine_settings;
