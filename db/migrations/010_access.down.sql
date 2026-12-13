DROP TABLE IF EXISTS audit_events;
DROP FUNCTION IF EXISTS audit_events_append_only();
DROP TABLE IF EXISTS user_sessions;
DROP TABLE IF EXISTS users;
ALTER TABLE api_keys DROP CONSTRAINT api_keys_role_check;
UPDATE api_keys SET role = CASE role WHEN 'viewer' THEN 'read' WHEN 'operator' THEN 'operate' ELSE 'admin' END;
ALTER TABLE api_keys RENAME COLUMN role TO scope;
ALTER TABLE api_keys ADD CONSTRAINT api_keys_scope_check CHECK (scope IN ('read', 'operate', 'admin'));
