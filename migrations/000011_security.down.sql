DELETE FROM auth_events WHERE kind IN ('signing_pin_changed', 'two_factor_enabled', 'two_factor_disabled');
ALTER TABLE auth_events DROP CONSTRAINT auth_events_kind_check;
ALTER TABLE auth_events ADD CONSTRAINT auth_events_kind_check CHECK (kind IN ('sign_in', 'sign_in_failed', 'password_changed', 'password_reset', 'email_changed'));
ALTER TABLE users DROP COLUMN IF EXISTS password_changed_at;
DROP TABLE IF EXISTS signing_tokens;
DROP TABLE IF EXISTS user_security;
DROP TABLE IF EXISTS sessions;
