CREATE TABLE cap_files (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    filename        TEXT NOT NULL,
    aid             TEXT NOT NULL,
    file_data       BYTEA NOT NULL,
    file_size       INT NOT NULL,
    sha256_hash     TEXT NOT NULL,
    load_file_hex   TEXT NOT NULL,
    sections        JSONB NOT NULL DEFAULT '[]'::jsonb,
    uploaded_by     TEXT,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE scripts (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name            TEXT NOT NULL,
    description     TEXT,
    target_tar      TEXT NOT NULL,
    commands        TEXT NOT NULL,
    command_count   INT NOT NULL DEFAULT 0,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE card_groups (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name            TEXT NOT NULL UNIQUE,
    description     TEXT,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE card_group_members (
    card_group_id   UUID NOT NULL REFERENCES card_groups(id) ON DELETE CASCADE,
    card_id         UUID NOT NULL REFERENCES cards(id) ON DELETE CASCADE,
    PRIMARY KEY (card_group_id, card_id)
);

-- Add foreign keys from campaigns to cap_files and scripts
ALTER TABLE campaigns
    ADD CONSTRAINT fk_campaigns_cap_file
    FOREIGN KEY (cap_file_id) REFERENCES cap_files(id) ON DELETE SET NULL;

ALTER TABLE campaigns
    ADD CONSTRAINT fk_campaigns_script
    FOREIGN KEY (script_id) REFERENCES scripts(id) ON DELETE SET NULL;

-- Dashboard KPI materialized view
CREATE MATERIALIZED VIEW dashboard_kpis AS
SELECT
    (SELECT count(*) FROM cards)                                          AS total_cards,
    (SELECT count(*) FROM cards WHERE status = 'active')                  AS active_cards,
    (SELECT count(*) FROM cards WHERE status = 'inactive')                AS inactive_cards,
    (SELECT count(*) FROM cards WHERE status = 'blocked')                 AS blocked_cards,
    (SELECT count(*) FROM campaigns)                                      AS total_campaigns,
    (SELECT count(*) FROM campaigns WHERE status = 'running')             AS running_campaigns,
    (SELECT count(*) FROM campaigns WHERE status = 'completed')           AS completed_campaigns,
    (SELECT count(*) FROM campaigns WHERE status = 'failed')              AS failed_campaigns,
    (SELECT count(*) FROM message_log)                                    AS total_messages,
    (SELECT count(*) FROM message_log WHERE direction = 'MT')             AS mt_messages,
    (SELECT count(*) FROM message_log WHERE direction = 'MO')             AS mo_messages,
    (SELECT count(*) FROM message_log WHERE dlr_status = 'DELIVRD')       AS delivered_messages,
    (SELECT count(*) FROM message_log WHERE dlr_status = 'UNDELIV')       AS undelivered_messages,
    (SELECT count(*) FROM cap_files)                                      AS total_cap_files,
    (SELECT count(*) FROM scripts)                                        AS total_scripts,
    now()                                                                 AS refreshed_at;

CREATE UNIQUE INDEX idx_dashboard_kpis_single_row ON dashboard_kpis (refreshed_at);
