DROP TABLE IF EXISTS invite_resends;
DROP TABLE IF EXISTS auth_events;
DROP TABLE IF EXISTS login_throttle;
DROP TABLE IF EXISTS otp_codes;
ALTER TABLE users DROP COLUMN IF EXISTS email_verified_at;
