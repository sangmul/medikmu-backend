DROP TABLE IF EXISTS integration_connections;
DROP TABLE IF EXISTS call_settings;
DROP TABLE IF EXISTS practitioner_profiles;
ALTER TABLE practitioner_credentials
    DROP COLUMN IF EXISTS licence_verified_by,
    DROP COLUMN IF EXISTS licence_verified_at,
    DROP COLUMN IF EXISTS stra_expiry;
