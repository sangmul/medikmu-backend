DROP TABLE IF EXISTS doctor_reviews;
DROP INDEX IF EXISTS doctor_profiles_public_idx;
DROP INDEX IF EXISTS doctor_profiles_id_uidx;
ALTER TABLE doctor_profiles DROP COLUMN IF EXISTS languages, DROP COLUMN IF EXISTS years_experience, DROP COLUMN IF EXISTS id;
