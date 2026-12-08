-- 006: SCP81 (GlobalPlatform Amendment B, RAM over HTTP over TLS-PSK).
--
-- * card_keys holds Security Domain keys by (card, key version, key id):
--   SCP81 PSK TLS keys (type '85') and their AES DEKs (type '88'). Values are
--   lab/test keys in the software key store; an HSM backend keeps references.
-- * scp81_cards says which SD and key set a card's admin sessions use and how
--   its PSK identity is formed; scp81_identities maps the identity a card
--   sends in ClientKeyExchange to its key (one row per key set, so a card that
--   moved to a new key set is still recognised).
-- * scp81_sessions records each admin session: TLS parameters and the result
--   of every script.
-- * Card states awaiting_session (trigger delivered, waiting for the card's
--   TLS connection) and in_session (admin session running) count as in
--   progress.
-- * The address a trigger tells the card to connect to (tag '84': OPEN
--   CHANNEL other address and port, tag '8A': Host) is set per card, per card
--   group or for the deployment, independently of where the TLS terminator
--   listens (NAT, WireGuard, relays).

CREATE TABLE card_keys (
    card_id    UUID NOT NULL REFERENCES cards(id) ON DELETE CASCADE,
    kvn        SMALLINT NOT NULL CHECK (kvn BETWEEN 1 AND 127),
    kid        SMALLINT NOT NULL CHECK (kid BETWEEN 1 AND 127),
    key_type   TEXT NOT NULL CHECK (key_type IN ('psk_tls', 'aes')),
    key_value  BYTEA NOT NULL,
    kcv        BYTEA NOT NULL,
    status     TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'pending', 'retired')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (card_id, kvn, kid)
);

CREATE TABLE scp81_cards (
    card_id         UUID PRIMARY KEY REFERENCES cards(id) ON DELETE CASCADE,
    sd_aid          BYTEA NOT NULL CHECK (length(sd_aid) BETWEEN 5 AND 16),
    eid             TEXT CHECK (eid ~ '^[0-9]{32}$'),
    identity_format TEXT NOT NULL CHECK (identity_format IN ('sgp02', 'opaque')),
    opaque_identity BYTEA CHECK (opaque_identity IS NULL OR length(opaque_identity) BETWEEN 1 AND 128),
    kvn             SMALLINT NOT NULL CHECK (kvn BETWEEN 1 AND 127),
    psk_kid         SMALLINT NOT NULL DEFAULT 1 CHECK (psk_kid BETWEEN 1 AND 126),
    connect_ip      INET,
    connect_port    INT CHECK (connect_port BETWEEN 1 AND 65535),
    http_host       TEXT,
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (identity_format <> 'sgp02' OR eid IS NOT NULL),
    CHECK (identity_format <> 'opaque' OR opaque_identity IS NOT NULL)
);

CREATE TABLE scp81_group_endpoints (
    card_group_id UUID PRIMARY KEY REFERENCES card_groups(id) ON DELETE CASCADE,
    connect_ip    INET NOT NULL,
    connect_port  INT NOT NULL CHECK (connect_port BETWEEN 1 AND 65535),
    http_host     TEXT,
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE scp81_identities (
    lookup_key BYTEA PRIMARY KEY,      -- 'sgp02:' + decoded TLVs, or 'opaque:' + the exact bytes
    identity   BYTEA NOT NULL,         -- as the card sends it
    card_id    UUID NOT NULL,
    kvn        SMALLINT NOT NULL,
    kid        SMALLINT NOT NULL,
    FOREIGN KEY (card_id, kvn, kid) REFERENCES card_keys (card_id, kvn, kid) ON DELETE CASCADE
);
CREATE INDEX idx_scp81_identities_card ON scp81_identities (card_id);

CREATE TABLE scp81_sessions (
    id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    campaign_id    UUID REFERENCES campaigns(id) ON DELETE CASCADE,
    card_id        UUID NOT NULL REFERENCES cards(id) ON DELETE CASCADE,
    trigger_msg_id UUID,
    attempt        INT NOT NULL DEFAULT 1,
    status         TEXT NOT NULL CHECK (status IN ('connected', 'interrupted', 'completed', 'failed')),
    kvn            SMALLINT,
    kid            SMALLINT,
    cipher         TEXT,
    tls_version    TEXT,
    peer           TEXT,
    max_fragment   INT,
    agent_id       TEXT,
    resumes        INT NOT NULL DEFAULT 0,
    steps          JSONB NOT NULL DEFAULT '[]',
    error          TEXT,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    finished_at    TIMESTAMPTZ
);
CREATE INDEX idx_scp81_sessions_card ON scp81_sessions (card_id, created_at DESC);
CREATE INDEX idx_scp81_sessions_campaign ON scp81_sessions (campaign_id, created_at DESC);

ALTER TABLE campaigns DROP CONSTRAINT IF EXISTS campaigns_campaign_type_check;
ALTER TABLE campaigns ADD CONSTRAINT campaigns_campaign_type_check
    CHECK (campaign_type IN ('rfm', 'script', 'ram', 'scp81'));

CREATE OR REPLACE VIEW campaign_stats AS
SELECT campaign_id,
       count(*)                                                                 AS total,
       count(*) FILTER (WHERE status IN ('pending', 'activating'))              AS pending,
       count(*) FILTER (WHERE status = 'queued')                                AS queued,
       count(*) FILTER (WHERE status IN ('in_progress', 'awaiting_dlr', 'awaiting_mo',
                                         'awaiting_session', 'in_session'))     AS in_progress,
       count(*) FILTER (WHERE status = 'completed')                             AS completed,
       count(*) FILTER (WHERE status = 'failed')                                AS failed,
       count(*) FILTER (WHERE status = 'skipped')                               AS skipped
FROM campaign_card_latest
GROUP BY campaign_id;
