DROP TRIGGER IF EXISTS audit_logs_no_change ON audit_logs;
DROP FUNCTION IF EXISTS audit_logs_append_only();
DROP INDEX IF EXISTS audit_logs_facility_patient_idx;
DROP INDEX IF EXISTS audit_logs_facility_time_idx;
DROP INDEX IF EXISTS audit_logs_public_id_idx;
ALTER TABLE audit_logs
    DROP COLUMN IF EXISTS ip, DROP COLUMN IF EXISTS metadata, DROP COLUMN IF EXISTS patient_id,
    DROP COLUMN IF EXISTS actor_role, DROP COLUMN IF EXISTS public_id;
