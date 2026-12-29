-- Sessions (one per refresh-token family), security preferences, the signing PIN and its single-use tokens.
CREATE TABLE sessions (
    id             uuid PRIMARY KEY, -- the refresh-token family id
    user_id        uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    device_name    text        NOT NULL DEFAULT '',
    platform       text        NOT NULL DEFAULT 'unknown' CHECK (platform IN ('web', 'android', 'ios', 'unknown')),
    ip             text        NOT NULL DEFAULT '',
    user_agent     text        NOT NULL DEFAULT '',
    created_at     timestamptz NOT NULL DEFAULT now(),
    last_active_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX sessions_user_idx ON sessions (user_id, last_active_at DESC);
-- Sessions that exist before this migration keep working and show up without device details.
INSERT INTO sessions (id, user_id, created_at, last_active_at)
SELECT family_id, user_id, min(created_at), max(created_at) FROM refresh_tokens GROUP BY family_id, user_id;

CREATE TABLE user_security (
    user_id               uuid PRIMARY KEY REFERENCES users (id) ON DELETE CASCADE,
    auto_lock_minutes     int         NOT NULL DEFAULT 15 CHECK (auto_lock_minutes IN (0, 5, 15, 30)),
    pin_on_lab_review     boolean     NOT NULL DEFAULT true,
    failed_signin_alert   boolean     NOT NULL DEFAULT true,
    sms_backup            boolean     NOT NULL DEFAULT false,
    two_step_enabled      boolean     NOT NULL DEFAULT false,
    signing_pin_hash      text,
    signing_pin_changed_at timestamptz,
    pin_failures          int         NOT NULL DEFAULT 0,
    pin_window_started    timestamptz,
    pin_locked_until      timestamptz,
    updated_at            timestamptz NOT NULL DEFAULT now()
);

-- Single-use proof that the PIN was just entered. Only the hash is stored.
CREATE TABLE signing_tokens (
    token_hash text PRIMARY KEY,
    user_id    uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    expires_at timestamptz NOT NULL,
    used_at    timestamptz,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX signing_tokens_user_idx ON signing_tokens (user_id);

ALTER TABLE users ADD COLUMN password_changed_at timestamptz;

ALTER TABLE auth_events DROP CONSTRAINT auth_events_kind_check;
ALTER TABLE auth_events ADD CONSTRAINT auth_events_kind_check CHECK (kind IN (
    'sign_in', 'sign_in_failed', 'password_changed', 'password_reset', 'email_changed',
    'signing_pin_changed', 'two_factor_enabled', 'two_factor_disabled'));
