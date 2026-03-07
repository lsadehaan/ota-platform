CREATE EXTENSION IF NOT EXISTS "pgcrypto";

CREATE TABLE profiles (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name            TEXT NOT NULL UNIQUE,
    max_concat_sms  INT NOT NULL DEFAULT 7,
    buffer_size     INT NOT NULL DEFAULT 180,
    pid             SMALLINT NOT NULL DEFAULT 0,
    dcs             SMALLINT NOT NULL DEFAULT 0,
    security_bytes_type TEXT NOT NULL DEFAULT 'WITH_LENGTHS_AND_UDHL',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE applications (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    profile_id      UUID NOT NULL REFERENCES profiles(id) ON DELETE CASCADE,
    name            TEXT NOT NULL,
    tar             BYTEA NOT NULL,
    kic_algo        TEXT NOT NULL DEFAULT 'DES',
    kic_mode        TEXT NOT NULL DEFAULT 'TRIPLE_DES_CBC_2_KEYS',
    kic_keyset_id   SMALLINT NOT NULL DEFAULT 1,
    kid_algo        TEXT NOT NULL DEFAULT 'DES',
    kid_mode        TEXT NOT NULL DEFAULT 'TRIPLE_DES_CBC_2_KEYS',
    kid_keyset_id   SMALLINT NOT NULL DEFAULT 1,
    certification_mode TEXT NOT NULL DEFAULT 'CC',
    ciphered        BOOLEAN NOT NULL DEFAULT true,
    counter_mode    TEXT NOT NULL DEFAULT 'COUNTER_REPLAY_OR_CHECK',
    por_mode        TEXT NOT NULL DEFAULT 'REPLY_ALWAYS',
    por_protocol    TEXT NOT NULL DEFAULT 'SMS_SUBMIT',
    por_ciphered    BOOLEAN NOT NULL DEFAULT false,
    por_cert_mode   TEXT NOT NULL DEFAULT 'NO_SECURITY',
    UNIQUE(profile_id, tar)
);

CREATE TABLE cards (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    iccid           TEXT NOT NULL UNIQUE,
    imsi            TEXT NOT NULL UNIQUE,
    msisdn          TEXT NOT NULL UNIQUE,
    profile_id      UUID NOT NULL REFERENCES profiles(id),
    enc_key         BYTEA NOT NULL,
    auth_key        BYTEA NOT NULL,
    kek             BYTEA,
    status          TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active','inactive','blocked')),
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE card_counters (
    card_id         UUID NOT NULL REFERENCES cards(id) ON DELETE CASCADE,
    application_id  UUID NOT NULL REFERENCES applications(id) ON DELETE CASCADE,
    counter_value   BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY (card_id, application_id)
);

CREATE TABLE campaigns (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name            TEXT NOT NULL,
    status          TEXT NOT NULL DEFAULT 'pending'
                    CHECK (status IN ('pending','running','paused','completed','failed')),
    campaign_type   TEXT NOT NULL DEFAULT 'script'
                    CHECK (campaign_type IN ('cap_load','applet_install','applet_delete','script')),
    cap_file_id     UUID,
    script_id       UUID,
    scheduled_at    TIMESTAMPTZ,
    max_retries     INT NOT NULL DEFAULT 3,
    throttle_sms_per_sec INT,
    max_concat_override INT,
    started_at      TIMESTAMPTZ,
    completed_at    TIMESTAMPTZ,
    created_by      TEXT,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE campaign_commands (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    campaign_id     UUID NOT NULL REFERENCES campaigns(id) ON DELETE CASCADE,
    sequence        INT NOT NULL,
    application_id  UUID NOT NULL REFERENCES applications(id),
    script          BYTEA NOT NULL,
    expect_response BOOLEAN NOT NULL DEFAULT true,
    UNIQUE(campaign_id, sequence)
);

CREATE TABLE campaign_cards (
    campaign_id     UUID NOT NULL REFERENCES campaigns(id) ON DELETE CASCADE,
    card_id         UUID NOT NULL REFERENCES cards(id) ON DELETE CASCADE,
    current_step    INT NOT NULL DEFAULT 0,
    status          TEXT NOT NULL DEFAULT 'pending'
                    CHECK (status IN ('pending','in_progress','success','failed','skipped')),
    retry_count     INT NOT NULL DEFAULT 0,
    last_error      TEXT,
    last_msg_id     UUID,
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (campaign_id, card_id)
);

CREATE TABLE message_log (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    campaign_id     UUID REFERENCES campaigns(id),
    card_id         UUID NOT NULL REFERENCES cards(id),
    direction       TEXT NOT NULL CHECK (direction IN ('MT','MO')),
    raw_payload     BYTEA NOT NULL,
    secured_payload BYTEA,
    status          TEXT NOT NULL DEFAULT 'created',
    smpp_message_id TEXT,
    dlr_status      TEXT,
    por_status_code SMALLINT,
    por_data        BYTEA,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_message_log_campaign ON message_log(campaign_id, card_id);
CREATE INDEX idx_message_log_smpp ON message_log(smpp_message_id);
CREATE INDEX idx_cards_msisdn ON cards(msisdn);
CREATE INDEX idx_cards_iccid ON cards(iccid);
