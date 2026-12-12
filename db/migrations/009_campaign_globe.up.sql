-- 009: campaign globe (docs/campaign-globe.md).
--
-- * Two location tables supplied by the operator: serving switches (MSC/VLR
--   global title prefix -> area) and radio cells (cell identity -> position).
-- * message_history.serving_node: the serving MSC/VLR the SMSC learned for an
--   MT (vendor TLV 0x1402 in the delivery receipt).
-- * campaign_card_geo: per campaign and SIM the outcome, the last known
--   serving switch and radio cell with their times, and the position used.
--   card_locations: the newest of these per SIM over all campaigns.
-- * Running totals per map cell and outcome (campaign_geo_cells, at the grid
--   levels 2, 4, ... 12), per serving switch region and per campaign, each
--   row stamped with a change number for incremental reads.
-- * campaign_geo_queue: the cards whose state or serving switch changed, filled
--   by triggers in the same transaction, emptied by the engine's projector.
-- * The simulator has its own tables (simulations, simulation_*). Simulated
--   SIMs never enter cards, campaigns or the campaign_* tables.

CREATE TABLE location_switches (
    gt_prefix   TEXT PRIMARY KEY CHECK (gt_prefix ~ '^[0-9]{1,15}$'),
    name        TEXT NOT NULL,
    region      TEXT NOT NULL,
    lat         DOUBLE PRECISION NOT NULL CHECK (lat BETWEEN -90 AND 90),
    lon         DOUBLE PRECISION NOT NULL CHECK (lon BETWEEN -180 AND 180),
    imported_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE location_cells (
    mcc         SMALLINT NOT NULL,
    mnc         SMALLINT NOT NULL,
    area        INT NOT NULL,     -- LAC or TAC
    cell        BIGINT NOT NULL,  -- CI, RNC-id*65536+C-id, ECI or NCI
    radio       TEXT NOT NULL DEFAULT '',
    lat         DOUBLE PRECISION NOT NULL CHECK (lat BETWEEN -90 AND 90),
    lon         DOUBLE PRECISION NOT NULL CHECK (lon BETWEEN -180 AND 180),
    region      TEXT NOT NULL DEFAULT '',
    imported_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (mcc, mnc, area, cell)
);

ALTER TABLE message_history ADD COLUMN serving_node TEXT;

CREATE TABLE card_locations (
    card_id        UUID PRIMARY KEY REFERENCES cards(id) ON DELETE CASCADE,
    switch_gt      TEXT NOT NULL DEFAULT '',
    switch_seen_at TIMESTAMPTZ,
    radio_cell     TEXT NOT NULL DEFAULT '',   -- mcc-mnc-area-cell
    radio_seen_at  TIMESTAMPTZ
);

-- Outcomes (geo.Outcome): 0 not_started, 1 waiting, 2 done, 3 not_delivered,
-- 4 refused, 5 no_reply, 6 other_failed, 7 skipped.
-- located_by: 0 none, 1 serving switch, 2 radio cell.
-- cell: the S2 leaf cell of the position (int64 with the bits of the cell id).
CREATE TABLE campaign_card_geo (
    campaign_id    UUID NOT NULL REFERENCES campaigns(id) ON DELETE CASCADE,
    card_id        UUID NOT NULL,
    transition_seq BIGINT NOT NULL DEFAULT 0,
    outcome        SMALLINT NOT NULL,
    switch_gt      TEXT NOT NULL DEFAULT '',
    switch_seen_at TIMESTAMPTZ,
    radio_cell     TEXT NOT NULL DEFAULT '',
    radio_seen_at  TIMESTAMPTZ,
    located_by     SMALLINT NOT NULL DEFAULT 0,
    cell           BIGINT,
    region         TEXT NOT NULL DEFAULT '',
    card_type      TEXT NOT NULL DEFAULT '',
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (campaign_id, card_id)
);
CREATE INDEX idx_ccg_campaign_cell ON campaign_card_geo (campaign_id, cell) WHERE cell IS NOT NULL;

CREATE SEQUENCE IF NOT EXISTS geo_change_seq;

CREATE TABLE campaign_geo_cells (
    campaign_id     UUID NOT NULL REFERENCES campaigns(id) ON DELETE CASCADE,
    level           SMALLINT NOT NULL,
    cell            BIGINT NOT NULL,
    n_not_started   BIGINT NOT NULL DEFAULT 0,
    n_waiting       BIGINT NOT NULL DEFAULT 0,
    n_done          BIGINT NOT NULL DEFAULT 0,
    n_not_delivered BIGINT NOT NULL DEFAULT 0,
    n_refused       BIGINT NOT NULL DEFAULT 0,
    n_no_reply      BIGINT NOT NULL DEFAULT 0,
    n_other_failed  BIGINT NOT NULL DEFAULT 0,
    n_skipped       BIGINT NOT NULL DEFAULT 0,
    changed_seq     BIGINT NOT NULL,
    PRIMARY KEY (campaign_id, level, cell)
);
CREATE INDEX idx_cgc_changed ON campaign_geo_cells (campaign_id, level, changed_seq);

CREATE TABLE campaign_geo_regions (
    campaign_id     UUID NOT NULL REFERENCES campaigns(id) ON DELETE CASCADE,
    region          TEXT NOT NULL,
    n_not_started   BIGINT NOT NULL DEFAULT 0,
    n_waiting       BIGINT NOT NULL DEFAULT 0,
    n_done          BIGINT NOT NULL DEFAULT 0,
    n_not_delivered BIGINT NOT NULL DEFAULT 0,
    n_refused       BIGINT NOT NULL DEFAULT 0,
    n_no_reply      BIGINT NOT NULL DEFAULT 0,
    n_other_failed  BIGINT NOT NULL DEFAULT 0,
    n_skipped       BIGINT NOT NULL DEFAULT 0,
    located         BIGINT NOT NULL DEFAULT 0,             -- SIMs with a position
    sx DOUBLE PRECISION NOT NULL DEFAULT 0,                -- sum of their unit vectors
    sy DOUBLE PRECISION NOT NULL DEFAULT 0,
    sz DOUBLE PRECISION NOT NULL DEFAULT 0,
    changed_seq     BIGINT NOT NULL,
    PRIMARY KEY (campaign_id, region)
);

CREATE TABLE campaign_geo_totals (
    campaign_id     UUID NOT NULL REFERENCES campaigns(id) ON DELETE CASCADE,
    located         BOOLEAN NOT NULL,
    n_not_started   BIGINT NOT NULL DEFAULT 0,
    n_waiting       BIGINT NOT NULL DEFAULT 0,
    n_done          BIGINT NOT NULL DEFAULT 0,
    n_not_delivered BIGINT NOT NULL DEFAULT 0,
    n_refused       BIGINT NOT NULL DEFAULT 0,
    n_no_reply      BIGINT NOT NULL DEFAULT 0,
    n_other_failed  BIGINT NOT NULL DEFAULT 0,
    n_skipped       BIGINT NOT NULL DEFAULT 0,
    changed_seq     BIGINT NOT NULL,
    PRIMARY KEY (campaign_id, located)
);

-- No key and no index: writers only append (never wait on each other), the
-- projector takes rows by ctid and removes duplicates itself.
CREATE TABLE campaign_geo_queue (
    campaign_id UUID NOT NULL,
    card_id     UUID NOT NULL
);

CREATE OR REPLACE FUNCTION campaign_geo_enqueue_states() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO campaign_geo_queue (campaign_id, card_id)
    SELECT campaign_id, card_id FROM new_states;
    RETURN NULL;
END $$;

CREATE TRIGGER card_execution_states_geo AFTER INSERT ON card_execution_states
    REFERENCING NEW TABLE AS new_states
    FOR EACH STATEMENT EXECUTE FUNCTION campaign_geo_enqueue_states();

CREATE OR REPLACE FUNCTION campaign_geo_enqueue_message() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.campaign_id IS NOT NULL THEN
        INSERT INTO campaign_geo_queue (campaign_id, card_id) VALUES (NEW.campaign_id, NEW.card_id);
    END IF;
    RETURN NULL;
END $$;

CREATE TRIGGER message_history_geo AFTER INSERT OR UPDATE OF serving_node ON message_history
    FOR EACH ROW WHEN (NEW.serving_node IS NOT NULL)
    EXECUTE FUNCTION campaign_geo_enqueue_message();

-- Simulator. campaign_id in simulation_* is the simulation (simulations.id).

CREATE TABLE simulations (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name         TEXT NOT NULL,
    sims         BIGINT NOT NULL CHECK (sims > 0),
    rate_per_sec INT NOT NULL CHECK (rate_per_sec > 0),
    status       TEXT NOT NULL DEFAULT 'generating'
                 CHECK (status IN ('generating', 'running', 'paused', 'completed', 'failed')),
    sent         BIGINT NOT NULL DEFAULT 0,  -- SIMs sent so far (in sim_no order)
    settled      BIGINT NOT NULL DEFAULT 0,  -- of them, SIMs with a final outcome
    seed         BIGINT NOT NULL,
    issues       JSONB NOT NULL DEFAULT '[]'::jsonb,
    error        TEXT NOT NULL DEFAULT '',
    created_by   TEXT,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    started_at   TIMESTAMPTZ,
    completed_at TIMESTAMPTZ
);

CREATE TABLE simulation_sims (
    campaign_id UUID NOT NULL REFERENCES simulations(id) ON DELETE CASCADE,
    sim_no      INT NOT NULL,     -- send order
    outcome     SMALLINT NOT NULL DEFAULT 0,
    located_by  SMALLINT NOT NULL,
    cell        BIGINT,
    region      TEXT NOT NULL DEFAULT '',
    switch_gt   TEXT NOT NULL DEFAULT '',
    radio_cell  TEXT NOT NULL DEFAULT '',
    card_type   TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (campaign_id, sim_no)
);
CREATE INDEX idx_ss_campaign_cell ON simulation_sims (campaign_id, cell) WHERE cell IS NOT NULL;

CREATE TABLE simulation_geo_cells (LIKE campaign_geo_cells INCLUDING DEFAULTS INCLUDING CONSTRAINTS);
ALTER TABLE simulation_geo_cells ADD PRIMARY KEY (campaign_id, level, cell),
    ADD FOREIGN KEY (campaign_id) REFERENCES simulations(id) ON DELETE CASCADE;
CREATE INDEX idx_sgc_changed ON simulation_geo_cells (campaign_id, level, changed_seq);

CREATE TABLE simulation_geo_regions (LIKE campaign_geo_regions INCLUDING DEFAULTS INCLUDING CONSTRAINTS);
ALTER TABLE simulation_geo_regions ADD PRIMARY KEY (campaign_id, region),
    ADD FOREIGN KEY (campaign_id) REFERENCES simulations(id) ON DELETE CASCADE;

CREATE TABLE simulation_geo_totals (LIKE campaign_geo_totals INCLUDING DEFAULTS INCLUDING CONSTRAINTS);
ALTER TABLE simulation_geo_totals ADD PRIMARY KEY (campaign_id, located),
    ADD FOREIGN KEY (campaign_id) REFERENCES simulations(id) ON DELETE CASCADE;
