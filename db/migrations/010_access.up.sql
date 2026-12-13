-- 010: named users, roles and the audit trail.
--
-- * Roles, the same for users and API keys: viewer (reads), operator (runs
--   campaigns and edits cards without keys), key_custodian (writes and imports
--   card keys), admin (everything, including users, keys and configuration).
--   API key scopes become roles: read -> viewer, operate -> operator,
--   admin -> admin.
-- * users: people who sign in to the console with a password (argon2id).
--   Users are disabled, never deleted, so the audit trail keeps its names.
-- * user_sessions: the console's sign-in sessions; only the SHA-256 of the
--   session token is stored.
-- * audit_events: append-only record of who did what. Never holds key values.

ALTER TABLE api_keys DROP CONSTRAINT api_keys_scope_check;
ALTER TABLE api_keys RENAME COLUMN scope TO role;
UPDATE api_keys SET role = CASE role WHEN 'read' THEN 'viewer' WHEN 'operate' THEN 'operator' ELSE 'admin' END;
ALTER TABLE api_keys ADD CONSTRAINT api_keys_role_check
    CHECK (role IN ('viewer', 'operator', 'key_custodian', 'admin'));

CREATE TABLE users (
    id                   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    username             TEXT NOT NULL,
    display_name         TEXT NOT NULL DEFAULT '',
    role                 TEXT NOT NULL CHECK (role IN ('viewer', 'operator', 'key_custodian', 'admin')),
    password_hash        TEXT NOT NULL,
    must_change_password BOOLEAN NOT NULL DEFAULT true,
    created_by           TEXT,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_sign_in_at      TIMESTAMPTZ,
    disabled_at          TIMESTAMPTZ,
    CHECK (username ~ '^[a-z0-9][a-z0-9._@-]{1,63}$')
);
CREATE UNIQUE INDEX users_username_key ON users (username);

CREATE TABLE user_sessions (
    token_hash   BYTEA PRIMARY KEY,            -- SHA-256 of the cookie value
    user_id      UUID NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_seen_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at   TIMESTAMPTZ NOT NULL,
    remote_addr  TEXT NOT NULL DEFAULT ''
);
CREATE INDEX user_sessions_user ON user_sessions (user_id);

CREATE TABLE audit_events (
    id          BIGSERIAL PRIMARY KEY,
    at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    actor_kind  TEXT NOT NULL CHECK (actor_kind IN ('user', 'key', 'console', 'engine', 'anonymous')),
    actor_id    TEXT NOT NULL DEFAULT '',
    actor_name  TEXT NOT NULL DEFAULT '',
    actor_role  TEXT NOT NULL DEFAULT '',
    action      TEXT NOT NULL,
    object_type TEXT NOT NULL DEFAULT '',
    object_id   TEXT NOT NULL DEFAULT '',
    outcome     TEXT NOT NULL CHECK (outcome IN ('ok', 'denied', 'failed')),
    status      INT  NOT NULL DEFAULT 0,       -- HTTP status of the request, 0 for engine events
    summary     TEXT NOT NULL DEFAULT '',
    details     JSONB,
    remote_addr TEXT NOT NULL DEFAULT ''
);
CREATE INDEX audit_events_at ON audit_events (at DESC);
CREATE INDEX audit_events_object ON audit_events (object_type, object_id, at DESC);
CREATE INDEX audit_events_actor ON audit_events (actor_name, at DESC);

-- Append-only: rows can be added, never changed or removed.
CREATE OR REPLACE FUNCTION audit_events_append_only() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'audit_events is append-only';
END $$;
CREATE TRIGGER audit_events_no_update BEFORE UPDATE OR DELETE ON audit_events
    FOR EACH ROW EXECUTE FUNCTION audit_events_append_only();
CREATE TRIGGER audit_events_no_truncate BEFORE TRUNCATE ON audit_events
    FOR EACH STATEMENT EXECUTE FUNCTION audit_events_append_only();
