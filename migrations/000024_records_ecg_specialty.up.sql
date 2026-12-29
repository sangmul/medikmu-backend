-- Records (Phase 2 #19): ECG recordings (measures, interpretation, one-shot review) and the append-only
-- "specialty data" store for structured chart panels (lesion map, eye exam, mental status, ...). Additive.
CREATE TABLE ecg_recordings (
    id               uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id      uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    patient_id       uuid        NOT NULL REFERENCES patients (id) ON DELETE RESTRICT,
    appointment_id   uuid        REFERENCES appointments (id) ON DELETE RESTRICT,
    recorded_at      timestamptz NOT NULL,
    rate_bpm         smallint    NOT NULL CHECK (rate_bpm BETWEEN 20 AND 300),
    pr_ms            smallint    NOT NULL CHECK (pr_ms BETWEEN 50 AND 400),
    qrs_ms           smallint    NOT NULL CHECK (qrs_ms BETWEEN 40 AND 250),
    qtc_ms           smallint    NOT NULL CHECK (qtc_ms BETWEEN 250 AND 700),
    rhythm           text        NOT NULL CHECK (char_length(rhythm) BETWEEN 1 AND 40),
    inverted_t_leads text[]      NOT NULL DEFAULT '{}'
        CHECK (inverted_t_leads <@ ARRAY['I','II','III','aVR','aVL','aVF','V1','V2','V3','V4','V5','V6']::text[]),
    interpretation   text        NOT NULL DEFAULT '' CHECK (char_length(interpretation) <= 2000),
    -- the device printout lives in object storage; one file belongs to one recording
    source_file_id   uuid        UNIQUE REFERENCES files (id) ON DELETE RESTRICT,
    reviewed_by      uuid        REFERENCES users (id) ON DELETE RESTRICT,
    reviewed_at      timestamptz,
    created_by       uuid        NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    created_at       timestamptz NOT NULL DEFAULT now(),
    -- review is one-shot: both columns are set together, never cleared (the service only updates where reviewed_at IS NULL)
    CONSTRAINT ecg_recordings_review_chk CHECK ((reviewed_by IS NULL) = (reviewed_at IS NULL))
);
CREATE INDEX ecg_recordings_patient_idx ON ecg_recordings (facility_id, patient_id, recorded_at DESC, id DESC);

-- One row per saved panel; the newest entry of a kind is the current one. Entries are immutable (edits are new rows).
CREATE TABLE specialty_entries (
    id             uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id    uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    patient_id     uuid        NOT NULL REFERENCES patients (id) ON DELETE RESTRICT,
    appointment_id uuid        REFERENCES appointments (id) ON DELETE RESTRICT,
    kind           text        NOT NULL CHECK (char_length(kind) BETWEEN 1 AND 40),
    data           jsonb       NOT NULL CHECK (jsonb_typeof(data) = 'object'),
    created_by     uuid        NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    created_at     timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX specialty_entries_patient_idx ON specialty_entries (facility_id, patient_id, kind, created_at DESC, id DESC);

CREATE FUNCTION specialty_entries_immutable() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% is append-only', TG_TABLE_NAME;
END;
$$;
CREATE TRIGGER specialty_entries_no_change BEFORE UPDATE OR DELETE ON specialty_entries
    FOR EACH ROW EXECUTE FUNCTION specialty_entries_immutable();
