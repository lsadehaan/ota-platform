DELETE FROM campaigns WHERE campaign_type = 'key_check';
ALTER TABLE campaigns DROP CONSTRAINT IF EXISTS campaigns_campaign_type_check;
ALTER TABLE campaigns ADD CONSTRAINT campaigns_campaign_type_check
    CHECK (campaign_type IN ('rfm', 'script', 'ram', 'scp81', 'key_rotation'));

ALTER TABLE applications
    ADD COLUMN kic_keyset_id SMALLINT NOT NULL DEFAULT 1,
    ADD COLUMN kid_keyset_id SMALLINT NOT NULL DEFAULT 1;
UPDATE applications a SET kic_keyset_id = s.kvn, kid_keyset_id = s.kvn
FROM (SELECT profile_id, min(kvn) AS kvn FROM cards GROUP BY profile_id) s
WHERE s.profile_id = a.profile_id;

ALTER TABLE cards DROP COLUMN key_state_at, DROP COLUMN key_state, DROP COLUMN kvn;
