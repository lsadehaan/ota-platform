-- Settings an admin changes in the console, one row. start_approval: which
-- campaigns need a second person to approve them before they start (off,
-- key_changes = key rotations, all). default_send_window prefills new
-- campaigns. message_retention_days: how long the message log keeps SMS, 0 for
-- ever (TimescaleDB retention policy, applied when it changes and at start).
CREATE TABLE engine_settings (
    id                     SMALLINT PRIMARY KEY DEFAULT 1 CHECK (id = 1),
    start_approval         TEXT NOT NULL DEFAULT 'off' CHECK (start_approval IN ('off', 'key_changes', 'all')),
    default_send_window    JSONB,
    message_retention_days INTEGER NOT NULL DEFAULT 0 CHECK (message_retention_days BETWEEN 0 AND 3650),
    updated_by             TEXT,
    updated_at             TIMESTAMPTZ
);
INSERT INTO engine_settings (id) VALUES (1);

-- A ceiling for the SMS of all campaigns together on the SMSC link.
ALTER TABLE smsc_link ADD COLUMN rate_cap_sms_per_sec INTEGER CHECK (rate_cap_sms_per_sec BETWEEN 1 AND 100000);

-- Send window: the campaign sends only between start and end in its time
-- zone, on the days given ({start, end, time_zone, days}); NULL sends any time.
ALTER TABLE campaigns ADD COLUMN send_window JSONB;

-- Second-person approval before start.
ALTER TABLE campaigns ADD COLUMN approved_by TEXT;
ALTER TABLE campaigns ADD COLUMN approved_at TIMESTAMPTZ;

-- Key rotation: PUT KEY of a pending SCP80 key set over SMS, per card.
ALTER TABLE campaigns DROP CONSTRAINT IF EXISTS campaigns_campaign_type_check;
ALTER TABLE campaigns ADD CONSTRAINT campaigns_campaign_type_check
    CHECK (campaign_type IN ('rfm', 'script', 'ram', 'scp81', 'key_rotation'));
