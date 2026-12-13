-- Whether the engine sends on its SMSC link. Off holds new SMS; the bind
-- stays up for receipts and answers of SMS already sent.
CREATE TABLE smsc_link (
    id          SMALLINT PRIMARY KEY DEFAULT 1 CHECK (id = 1),
    sending     BOOLEAN NOT NULL DEFAULT true,
    reason      TEXT NOT NULL DEFAULT '',
    changed_by  TEXT,
    changed_at  TIMESTAMPTZ
);
INSERT INTO smsc_link (id) VALUES (1);

-- A card group by rule: its cards are those that match when a campaign is
-- created (ICCID range, IMSI prefix, profile), not a stored member list.
ALTER TABLE card_groups ADD COLUMN rule JSONB;

-- Script versions: every saved state of a script, with who saved it.
ALTER TABLE scripts ADD COLUMN version INTEGER NOT NULL DEFAULT 1;
ALTER TABLE scripts ADD COLUMN updated_by TEXT;
CREATE TABLE script_versions (
    script_id   UUID NOT NULL REFERENCES scripts(id) ON DELETE CASCADE,
    version     INTEGER NOT NULL,
    name        TEXT NOT NULL,
    description TEXT,
    target_tar  TEXT NOT NULL,
    commands    TEXT NOT NULL,
    saved_by    TEXT,
    saved_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (script_id, version)
);
INSERT INTO script_versions (script_id, version, name, description, target_tar, commands, saved_at)
SELECT id, 1, name, description, target_tar, commands, updated_at FROM scripts;
