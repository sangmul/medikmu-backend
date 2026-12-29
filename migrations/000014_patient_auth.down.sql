DROP INDEX IF EXISTS otp_codes_ip_idx;
ALTER TABLE otp_codes DROP COLUMN IF EXISTS ip;
DELETE FROM otp_codes WHERE purpose IN ('phone_sign_in', 'phone_reset', 'phone_verification', 'registration_token');
ALTER TABLE otp_codes DROP CONSTRAINT otp_codes_purpose_check;
ALTER TABLE otp_codes ADD CONSTRAINT otp_codes_purpose_check CHECK (purpose IN ('password_reset', 'email_verification', 'email_change', 'reset_token'));
ALTER TABLE users DROP COLUMN IF EXISTS consent_at, DROP COLUMN IF EXISTS locale, DROP COLUMN IF EXISTS avatar_file_id;
-- Phone-only accounts cannot satisfy the old NOT NULL constraints: remove them first.
DELETE FROM users WHERE email IS NULL OR password_hash IS NULL;
ALTER TABLE users ALTER COLUMN password_hash SET NOT NULL;
ALTER TABLE users ALTER COLUMN email SET NOT NULL;
