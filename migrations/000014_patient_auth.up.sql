-- Patient app auth: phone-only accounts, phone OTP, avatar, locale and recorded consent.

-- A phone-only account has no e-mail and no password yet. UNIQUE still holds for the rows that have an e-mail.
ALTER TABLE users ALTER COLUMN email DROP NOT NULL;
ALTER TABLE users ALTER COLUMN password_hash DROP NOT NULL;
ALTER TABLE users
    ADD COLUMN avatar_file_id uuid REFERENCES files (id) ON DELETE SET NULL,
    ADD COLUMN locale         text NOT NULL DEFAULT 'id' CHECK (locale IN ('id', 'en')),
    ADD COLUMN consent_at     timestamptz;

-- Phone codes reuse the one-time-code table: target is the canonical phone number, the registration token is stored
-- hashed like the reset token. ip lets the per-IP hourly limit be counted in Postgres.
ALTER TABLE otp_codes DROP CONSTRAINT otp_codes_purpose_check;
ALTER TABLE otp_codes ADD CONSTRAINT otp_codes_purpose_check CHECK (purpose IN (
    'password_reset', 'email_verification', 'email_change', 'reset_token',
    'phone_sign_in', 'phone_reset', 'phone_verification', 'registration_token'));
ALTER TABLE otp_codes ADD COLUMN ip text NOT NULL DEFAULT '';
CREATE INDEX otp_codes_ip_idx ON otp_codes (ip, created_at) WHERE ip <> '';
