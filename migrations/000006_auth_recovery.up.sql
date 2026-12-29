-- E-mail verification, OTP / reset tokens, login throttling, auth events and invite resends.
ALTER TABLE users ADD COLUMN email_verified_at timestamptz;

-- One-time codes and reset tokens. Only keyed hashes are stored, never the code or token.
-- purpose: password_reset | email_verification | email_change | reset_token
CREATE TABLE otp_codes (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id     uuid        REFERENCES users (id) ON DELETE CASCADE,
    purpose     text        NOT NULL CHECK (purpose IN ('password_reset', 'email_verification', 'email_change', 'reset_token')),
    target      text        NOT NULL, -- e-mail (or the token hash for reset_token)
    code_hash   text        NOT NULL,
    attempts    int         NOT NULL DEFAULT 0,
    expires_at  timestamptz NOT NULL,
    consumed_at timestamptz,
    created_at  timestamptz NOT NULL DEFAULT now()
);
-- Sending a new code invalidates the old one: at most one active code per (purpose, target).
CREATE UNIQUE INDEX otp_codes_active_uidx ON otp_codes (purpose, target) WHERE consumed_at IS NULL;
CREATE INDEX otp_codes_target_idx ON otp_codes (purpose, target, created_at);
CREATE INDEX otp_codes_user_idx ON otp_codes (user_id, purpose) WHERE consumed_at IS NULL;

-- Per-account login throttle, keyed by sha256(lower(email)) so unknown e-mails behave identically.
CREATE TABLE login_throttle (
    key_hash     text PRIMARY KEY,
    failures     int         NOT NULL DEFAULT 0,
    locked_until timestamptz,
    updated_at   timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX login_throttle_updated_idx ON login_throttle (updated_at);

-- Sign-in and credential events. No plaintext e-mail for unknown users.
CREATE TABLE auth_events (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id    uuid        REFERENCES users (id) ON DELETE CASCADE,
    email_hash text        NOT NULL DEFAULT '',
    kind       text        NOT NULL CHECK (kind IN ('sign_in', 'sign_in_failed', 'password_changed', 'password_reset', 'email_changed')),
    ip         text        NOT NULL DEFAULT '',
    user_agent text        NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX auth_events_user_idx ON auth_events (user_id, created_at DESC);

-- Invite resends, for the 3-per-day limit.
CREATE TABLE invite_resends (
    id         bigserial PRIMARY KEY,
    invite_id  uuid        NOT NULL REFERENCES invites (id) ON DELETE CASCADE,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX invite_resends_invite_idx ON invite_resends (invite_id, created_at);
