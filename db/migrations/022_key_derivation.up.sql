-- 022: TLS PSKs computed from a master key by a script (docs/key-derivation.md).
--
-- * derivation_methods names a method; its scripts are derivation_method_versions.
--   A version never changes; a change is a new version. active_version is the one
--   the engines run. They read it with every handshake, so a change reaches all.
-- * master_keys holds the master keys by label: wrapped like the card keys
--   (provider software), or the name of a key that stays in an HSM.
-- * scp81_cards: a card with psk_source 'derived' names its method and the
--   master keys it may use. The label in the card's identity selects one of them.
--
-- Until now psk_deriver named Go code compiled into the engine. This
-- repository never had any, so such a card had no PSK here. A build with code
-- of its own must move its method into a script first.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM scp81_cards WHERE psk_source = 'derived') THEN
        RAISE EXCEPTION 'cards use a PSK deriver compiled into the engine: see docs/upgrading.md, migration 022';
    END IF;
END $$;

CREATE TABLE derivation_methods (
    id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name           TEXT NOT NULL CHECK (name ~ '^[a-z0-9][a-z0-9._-]{0,63}$'),
    description    TEXT NOT NULL DEFAULT '',
    active_version INT,
    created_by     TEXT,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX derivation_methods_name_key ON derivation_methods (name);

CREATE TABLE derivation_method_versions (
    method_id     UUID NOT NULL REFERENCES derivation_methods (id) ON DELETE CASCADE,
    version       INT NOT NULL CHECK (version > 0),
    source        TEXT NOT NULL,
    source_sha256 BYTEA NOT NULL CHECK (source_sha256 = sha256(convert_to(source, 'UTF8'))),
    vectors       TEXT NOT NULL,       -- JSON; the keys in it are test keys
    created_by    TEXT,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (method_id, version)
);
ALTER TABLE derivation_methods ADD CONSTRAINT derivation_methods_active_fkey
    FOREIGN KEY (id, active_version) REFERENCES derivation_method_versions (method_id, version);

CREATE OR REPLACE FUNCTION derivation_versions_immutable() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'a version of a derivation method never changes';
END $$;
CREATE TRIGGER derivation_versions_no_update BEFORE UPDATE ON derivation_method_versions
    FOR EACH ROW EXECUTE FUNCTION derivation_versions_immutable();

CREATE TABLE master_keys (
    label       TEXT PRIMARY KEY CHECK (label ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$'),
    algorithm   TEXT NOT NULL CHECK (algorithm IN ('aes', 'des', 'hmac')),
    provider    TEXT NOT NULL,         -- 'software', or the HSM provider
    key_length  SMALLINT,              -- software
    wrapped_key BYTEA,                 -- software: as card_keys.wrapped_key
    wrap_key_id TEXT,
    hsm_label   TEXT,                  -- HSM: the key's name there
    kcv         BYTEA NOT NULL CHECK (length(kcv) = 3),
    kcv_method  TEXT NOT NULL CHECK (kcv_method IN ('aes_zero', 'aes_01', 'des_zero', 'hmac_sha256')),
    created_by  TEXT,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (CASE WHEN provider = 'software'
           THEN key_length IS NOT NULL AND wrapped_key IS NOT NULL AND wrap_key_id IS NOT NULL AND hsm_label IS NULL
           ELSE key_length IS NULL AND wrapped_key IS NULL AND wrap_key_id IS NULL AND hsm_label IS NOT NULL END)
);

ALTER TABLE scp81_cards
    DROP COLUMN psk_deriver,
    DROP COLUMN psk_master_key_ref,
    ADD COLUMN psk_method_id   UUID REFERENCES derivation_methods (id),
    ADD COLUMN psk_master_keys TEXT[] CHECK (psk_master_keys IS NULL OR cardinality(psk_master_keys) BETWEEN 1 AND 8),
    ADD CONSTRAINT scp81_cards_derived_check CHECK (CASE WHEN psk_source = 'derived'
        THEN psk_method_id IS NOT NULL AND psk_master_keys IS NOT NULL
        ELSE psk_method_id IS NULL AND psk_master_keys IS NULL END);
-- Which cards use a method or a master key: asked before one is deleted.
CREATE INDEX idx_scp81_cards_psk_method ON scp81_cards (psk_method_id) WHERE psk_method_id IS NOT NULL;
CREATE INDEX idx_scp81_cards_psk_master_keys ON scp81_cards USING gin (psk_master_keys) WHERE psk_master_keys IS NOT NULL;
