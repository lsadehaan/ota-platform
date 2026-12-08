-- Down cannot restore plaintext keys (that needs the master key): the cards
-- get empty key columns back and must be re-keyed.
ALTER TABLE cards ADD COLUMN IF NOT EXISTS enc_key BYTEA;
ALTER TABLE cards ADD COLUMN IF NOT EXISTS auth_key BYTEA;
ALTER TABLE cards ADD COLUMN IF NOT EXISTS kek BYTEA;
DROP TABLE IF EXISTS card_keys;
DROP TABLE IF EXISTS key_import_batches;
