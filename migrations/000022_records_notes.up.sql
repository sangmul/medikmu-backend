-- Records (Phase 2 #17): visit notes (encounters), append-only addenda and legal revisions.
-- Additive. A signed note is immutable: the database refuses any change to it, not only the service.
CREATE TABLE encounters (
    id             uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id    uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    patient_id     uuid        NOT NULL REFERENCES patients (id) ON DELETE RESTRICT,
    appointment_id uuid        UNIQUE REFERENCES appointments (id) ON DELETE RESTRICT,
    doctor_user_id uuid        NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    specialty      text        NOT NULL CHECK (specialty IN ('pediatrics', 'general_practice', 'internal_medicine', 'cardiology',
                                   'obgyn', 'dentistry', 'dermatology', 'ophthalmology', 'psychiatry', 'ent', 'neurology', 'orthopedics')),
    status         text        NOT NULL DEFAULT 'draft' CHECK (status IN ('draft', 'signed')),
    sections       jsonb       NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(sections) = 'object'),
    version        integer     NOT NULL DEFAULT 1 CHECK (version >= 1),
    signed_at      timestamptz,
    signed_by      uuid        REFERENCES users (id) ON DELETE RESTRICT,
    -- last time an autosave wrote an audit row (the autosave audit is throttled to one row per minute)
    last_audit_at  timestamptz,
    created_at     timestamptz NOT NULL DEFAULT now(),
    updated_at     timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT encounters_signed_chk CHECK ((status = 'signed') = (signed_at IS NOT NULL AND signed_by IS NOT NULL))
);
CREATE INDEX encounters_patient_idx ON encounters (facility_id, patient_id, created_at DESC, id DESC);
CREATE INDEX encounters_doctor_idx  ON encounters (facility_id, doctor_user_id, status);

CREATE FUNCTION encounters_signed_immutable() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'encounters are never deleted';
    END IF;
    IF OLD.status = 'signed' THEN
        RAISE EXCEPTION 'a signed encounter is immutable';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER encounters_signed_no_change BEFORE UPDATE OR DELETE ON encounters
    FOR EACH ROW EXECUTE FUNCTION encounters_signed_immutable();

-- Addenda to a signed note. Append-only.
CREATE TABLE encounter_addenda (
    id           uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id  uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    encounter_id uuid        NOT NULL REFERENCES encounters (id) ON DELETE RESTRICT,
    text         text        NOT NULL CHECK (char_length(text) BETWEEN 1 AND 4000),
    added_by     uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at   timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX encounter_addenda_idx ON encounter_addenda (facility_id, encounter_id, created_at, id);

-- Saved states of a note kept for traceability (Permenkes 24/2022): written on sign and on every 10th version.
-- Append-only.
CREATE TABLE encounter_revisions (
    facility_id  uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    encounter_id uuid        NOT NULL REFERENCES encounters (id) ON DELETE RESTRICT,
    version      integer     NOT NULL,
    sections     jsonb       NOT NULL,
    saved_at     timestamptz NOT NULL,
    saved_by     uuid        REFERENCES users (id) ON DELETE SET NULL,
    PRIMARY KEY (encounter_id, version)
);

CREATE FUNCTION encounter_append_only() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% is append-only', TG_TABLE_NAME;
END;
$$;
CREATE TRIGGER encounter_addenda_no_change BEFORE UPDATE OR DELETE ON encounter_addenda
    FOR EACH ROW EXECUTE FUNCTION encounter_append_only();
CREATE TRIGGER encounter_revisions_no_change BEFORE UPDATE OR DELETE ON encounter_revisions
    FOR EACH ROW EXECUTE FUNCTION encounter_append_only();
