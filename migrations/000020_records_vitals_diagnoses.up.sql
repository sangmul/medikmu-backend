-- Records (Phase 2 #16): vitals per visit, diagnoses, and the global ICD-10 catalog (seeded by 000021).
-- Additive. pg_trgm serves the "every typed word is contained in the name" search of the catalog.
CREATE EXTENSION IF NOT EXISTS pg_trgm;

-- One set of vitals per visit (the appointment row). Saving again replaces the row; the replaced set is copied to
-- visit_vitals_history first. Check constraints repeat the ranges the service validates.
CREATE TABLE visit_vitals (
    id             uuid         PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id    uuid         NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    appointment_id uuid         NOT NULL UNIQUE REFERENCES appointments (id) ON DELETE RESTRICT,
    patient_id     uuid         NOT NULL REFERENCES patients (id) ON DELETE RESTRICT,
    weight_kg      numeric(5,1) NOT NULL CHECK (weight_kg BETWEEN 1 AND 250),
    height_cm      numeric(5,1) CHECK (height_cm BETWEEN 30 AND 230),
    temp_c         numeric(3,1) CHECK (temp_c BETWEEN 33 AND 43),
    hr_bpm         smallint     CHECK (hr_bpm BETWEEN 30 AND 220),
    spo2_pct       smallint     CHECK (spo2_pct BETWEEN 50 AND 100),
    bp_sys         smallint     CHECK (bp_sys BETWEEN 60 AND 260),
    bp_dia         smallint     CHECK (bp_dia BETWEEN 30 AND 160),
    measured_by    uuid         REFERENCES users (id) ON DELETE SET NULL,
    measured_at    timestamptz  NOT NULL DEFAULT now(),
    updated_at     timestamptz  NOT NULL DEFAULT now(),
    CONSTRAINT visit_vitals_bp_both_chk CHECK ((bp_sys IS NULL) = (bp_dia IS NULL)),
    CONSTRAINT visit_vitals_bp_order_chk CHECK (bp_sys IS NULL OR bp_sys > bp_dia)
);
CREATE INDEX visit_vitals_patient_idx ON visit_vitals (facility_id, patient_id, measured_at DESC);

-- Replaced sets. Append-only: clinical data is never edited in place or deleted.
CREATE TABLE visit_vitals_history (
    id             uuid         PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id    uuid         NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    appointment_id uuid         NOT NULL REFERENCES appointments (id) ON DELETE RESTRICT,
    patient_id     uuid         NOT NULL REFERENCES patients (id) ON DELETE RESTRICT,
    weight_kg      numeric(5,1) NOT NULL,
    height_cm      numeric(5,1),
    temp_c         numeric(3,1),
    hr_bpm         smallint,
    spo2_pct       smallint,
    bp_sys         smallint,
    bp_dia         smallint,
    measured_by    uuid,
    measured_at    timestamptz  NOT NULL,
    replaced_by    uuid,
    replaced_at    timestamptz  NOT NULL DEFAULT now()
);
CREATE INDEX visit_vitals_history_visit_idx ON visit_vitals_history (facility_id, appointment_id, replaced_at);

CREATE FUNCTION visit_vitals_history_append_only() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'visit_vitals_history is append-only';
END;
$$;
CREATE TRIGGER visit_vitals_history_no_change BEFORE UPDATE OR DELETE ON visit_vitals_history
    FOR EACH ROW EXECUTE FUNCTION visit_vitals_history_append_only();

-- Diagnoses on a patient's chart. code is NULL for a working diagnosis without ICD-10. Removal is soft.
CREATE TABLE diagnoses (
    id             uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id    uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    patient_id     uuid        NOT NULL REFERENCES patients (id) ON DELETE RESTRICT,
    appointment_id uuid        REFERENCES appointments (id) ON DELETE RESTRICT,
    code           text        CHECK (code IS NULL OR code ~ '^[A-Z][0-9]{2}(\.[0-9A-Z]{1,4})?$'),
    title          text        NOT NULL CHECK (char_length(title) BETWEEN 1 AND 200),
    kind           text        NOT NULL DEFAULT 'secondary' CHECK (kind IN ('primary', 'secondary')),
    status         text        NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'workup', 'resolved')),
    note           text        NOT NULL DEFAULT '' CHECK (char_length(note) <= 1000),
    since          date        NOT NULL,
    resolved_on    date,
    added_by       uuid        REFERENCES users (id) ON DELETE SET NULL,
    removed_at     timestamptz,
    removed_by     uuid        REFERENCES users (id) ON DELETE SET NULL,
    removed_reason text        CHECK (removed_reason IS NULL OR char_length(removed_reason) <= 200),
    created_at     timestamptz NOT NULL DEFAULT now(),
    updated_at     timestamptz NOT NULL DEFAULT now()
);
-- At most one primary diagnosis per visit while it is on the chart; also the guard for two simultaneous inserts.
CREATE UNIQUE INDEX diagnoses_primary_visit_uidx ON diagnoses (appointment_id)
    WHERE kind = 'primary' AND removed_at IS NULL AND appointment_id IS NOT NULL;
CREATE INDEX diagnoses_patient_idx ON diagnoses (facility_id, patient_id, created_at DESC, id DESC);
CREATE INDEX diagnoses_visit_idx ON diagnoses (facility_id, appointment_id) WHERE appointment_id IS NOT NULL;

-- ICD-10 catalog. GLOBAL on purpose: public WHO reference data, not tenant data, so it has no facility_id (a documented
-- exception to the tenant rule in CLAUDE.md). code_norm (lower case, no dot) is what the search compares.
CREATE TABLE icd10_codes (
    code        text    PRIMARY KEY CHECK (code ~ '^[A-Z][0-9]{2}(\.[0-9A-Z]{1,4})?$'),
    code_norm   text    GENERATED ALWAYS AS (lower(replace(code, '.', ''))) STORED,
    name_en     text    NOT NULL,
    name_id     text    NOT NULL,
    group_name  text    NOT NULL,
    is_billable boolean NOT NULL DEFAULT true
);
CREATE INDEX icd10_codes_norm_idx ON icd10_codes (code_norm text_pattern_ops);
CREATE INDEX icd10_codes_name_en_trgm ON icd10_codes USING gin (lower(name_en) gin_trgm_ops);
CREATE INDEX icd10_codes_name_id_trgm ON icd10_codes USING gin (lower(name_id) gin_trgm_ops);
