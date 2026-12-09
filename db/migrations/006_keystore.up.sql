-- 006: encrypted card key store.
--
-- card_keys holds every card key by (card, key version number, key id):
-- SCP80 KIc/KID/KIK (key set = KVN, KID 1/2/3), SCP81 TLS PSKs and DEKs.
-- Values are wrapped (envelope encryption) under the key store master key:
-- wrapped_key = AES-256-GCM nonce || ciphertext || tag with AAD binding the
-- row (card, KVN, KID, key type), wrap_key_id names the master key.
--
-- The plaintext columns cards.enc_key/auth_key/kek are moved into card_keys
-- and dropped by the Go migration step 006_keystore_encrypt (it needs the
-- master key), which runs right after this file.

CREATE TABLE key_import_batches (
    id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    source     TEXT NOT NULL,
    mode       TEXT NOT NULL CHECK (mode IN ('insert-only', 'upsert')),
    verify_kcv BOOLEAN NOT NULL,
    cards      INT NOT NULL,
    keys       INT NOT NULL,
    created_by TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE card_keys (
    card_id         UUID NOT NULL REFERENCES cards(id) ON DELETE CASCADE,
    kvn             SMALLINT NOT NULL CHECK (kvn BETWEEN 1 AND 127),
    kid             SMALLINT NOT NULL CHECK (kid BETWEEN 1 AND 127),
    key_type        TEXT NOT NULL CHECK (key_type IN ('scp80_kic', 'scp80_kid', 'scp80_kik', 'scp81_psk', 'scp81_dek')),
    usage           TEXT NOT NULL CHECK (usage IN ('enc', 'mac', 'dek', 'psk')),
    algorithm       TEXT NOT NULL CHECK (algorithm IN ('des', 'aes', 'psk')),
    key_length      SMALLINT NOT NULL CHECK (key_length BETWEEN 8 AND 64),
    wrapped_key     BYTEA NOT NULL,
    wrap_key_id     TEXT NOT NULL,
    kcv             BYTEA NOT NULL CHECK (length(kcv) = 3),
    kcv_method      TEXT NOT NULL CHECK (kcv_method IN ('aes_zero', 'aes_01', 'des_zero', 'sha1')),
    kcv_source      TEXT NOT NULL CHECK (kcv_source IN ('received', 'computed')),
    status          TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'pending', 'retired')),
    import_batch_id UUID REFERENCES key_import_batches(id) ON DELETE SET NULL,
    source_file     TEXT,
    source_line     INT,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (card_id, kvn, kid)
);
CREATE INDEX idx_card_keys_batch ON card_keys (import_batch_id) WHERE import_batch_id IS NOT NULL;
