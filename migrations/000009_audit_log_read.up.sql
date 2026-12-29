-- Audit log read API: columns the feed needs, indexes for the facility feed, and database-enforced append-only.
ALTER TABLE audit_logs
    ADD COLUMN public_id  uuid  NOT NULL DEFAULT gen_random_uuid(),
    ADD COLUMN actor_role text,
    ADD COLUMN patient_id uuid,
    ADD COLUMN metadata   jsonb NOT NULL DEFAULT '{}',
    ADD COLUMN ip         text;

CREATE UNIQUE INDEX audit_logs_public_id_idx ON audit_logs (public_id);
CREATE INDEX audit_logs_facility_time_idx ON audit_logs (facility_id, created_at DESC, public_id);
CREATE INDEX audit_logs_facility_patient_idx ON audit_logs (facility_id, patient_id, created_at) WHERE patient_id IS NOT NULL;

-- Entries are never changed or removed (retention is at least the medical-record period; there is no purge).
CREATE FUNCTION audit_logs_append_only() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'audit_logs is append-only';
END;
$$;
CREATE TRIGGER audit_logs_no_change BEFORE UPDATE OR DELETE ON audit_logs
    FOR EACH ROW EXECUTE FUNCTION audit_logs_append_only();
