-- Each card has its own SCP80 key set (cards.kvn): every OTA SMS to the card
-- is secured with the card's active KIc and KID of that set. A key rotation
-- moves one card to its new set as soon as the card confirms it, so the
-- applications no longer name key sets (kic_keyset_id, kid_keyset_id).
--
-- cards.key_state records the last key check that did not end well:
--   rotation_not_applied  the card still works with its current keys; the new ones were not loaded
--   needs_attention       the card answered neither with its current keys nor with the new ones
-- NULL: nothing to report.

ALTER TABLE cards
    ADD COLUMN kvn SMALLINT NOT NULL DEFAULT 1 CHECK (kvn BETWEEN 1 AND 15),
    ADD COLUMN key_state TEXT CHECK (key_state IN ('rotation_not_applied', 'needs_attention')),
    ADD COLUMN key_state_at TIMESTAMPTZ;

-- The set the card used until now: the one its profile's first application
-- named, if the card has an active KIc there; else the card's lowest set
-- with an active KIc; else the application's set; else 1.
WITH app AS (
    SELECT DISTINCT ON (profile_id) profile_id, kic_keyset_id AS kvn
    FROM applications
    ORDER BY profile_id, name, id
), active AS (
    SELECT card_id, array_agg(kvn ORDER BY kvn) AS sets
    FROM card_keys
    WHERE key_type = 'scp80_kic' AND status = 'active' AND kvn BETWEEN 1 AND 15
    GROUP BY card_id
), pick AS (
    SELECT c.id,
           CASE WHEN app.kvn = ANY (active.sets) THEN app.kvn
                WHEN active.sets IS NOT NULL THEN active.sets[1]
                WHEN app.kvn BETWEEN 1 AND 15 THEN app.kvn
                ELSE 1 END AS kvn
    FROM cards c
    LEFT JOIN app ON app.profile_id = c.profile_id
    LEFT JOIN active ON active.card_id = c.id
)
UPDATE cards c SET kvn = pick.kvn FROM pick WHERE pick.id = c.id AND c.kvn <> pick.kvn;

ALTER TABLE applications DROP COLUMN kic_keyset_id, DROP COLUMN kid_keyset_id;

-- key_check: the engine probes a card with a harmless command to learn which
-- of its key sets works (the manual "Check card keys").
ALTER TABLE campaigns DROP CONSTRAINT IF EXISTS campaigns_campaign_type_check;
ALTER TABLE campaigns ADD CONSTRAINT campaigns_campaign_type_check
    CHECK (campaign_type IN ('rfm', 'script', 'ram', 'scp81', 'key_rotation', 'key_check'));
