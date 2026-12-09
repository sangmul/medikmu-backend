-- Records (Phase 2 #18): doctor sketches (a flattened image kept in the files module, plus numbered pins) and the
-- dental odontogram (one current chart per patient, kept as append-only revisions). Additive.
CREATE TABLE sketches (
    id             uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id    uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    patient_id     uuid        NOT NULL REFERENCES patients (id) ON DELETE RESTRICT,
    appointment_id uuid        REFERENCES appointments (id) ON DELETE RESTRICT,
    encounter_id   uuid        REFERENCES encounters (id) ON DELETE RESTRICT,
    template_id    text        NOT NULL CHECK (char_length(template_id) BETWEEN 1 AND 40),
    title          text        NOT NULL CHECK (char_length(title) BETWEEN 1 AND 200),
    -- the image lives in object storage; this row only keeps the file id. One file belongs to one sketch.
    file_id        uuid        NOT NULL UNIQUE REFERENCES files (id) ON DELETE RESTRICT,
    width          integer     NOT NULL CHECK (width BETWEEN 1 AND 5000),
    height         integer     NOT NULL CHECK (height BETWEEN 1 AND 5000),
    pins           jsonb       NOT NULL DEFAULT '[]'::jsonb CHECK (jsonb_typeof(pins) = 'array' AND jsonb_array_length(pins) <= 50),
    created_by     uuid        NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    created_at     timestamptz NOT NULL DEFAULT now(),
    -- soft remove ("entered in error"): the row and the image stay for traceability
    removed_at     timestamptz,
    removed_by     uuid        REFERENCES users (id) ON DELETE SET NULL,
    CONSTRAINT sketches_removed_chk CHECK (removed_at IS NOT NULL OR removed_by IS NULL)
);
CREATE INDEX sketches_patient_idx ON sketches (facility_id, patient_id, created_at DESC, id DESC) WHERE removed_at IS NULL;
CREATE INDEX sketches_visit_idx   ON sketches (facility_id, appointment_id, created_at, id) WHERE removed_at IS NULL AND appointment_id IS NOT NULL;
CREATE INDEX sketches_record_idx  ON sketches (facility_id, encounter_id) WHERE removed_at IS NULL AND encounter_id IS NOT NULL;

-- Every save of the chart is a new row; the current chart is the highest revision. Append-only.
CREATE TABLE odontogram_revisions (
    id            uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id   uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    patient_id    uuid        NOT NULL REFERENCES patients (id) ON DELETE RESTRICT,
    revision      integer     NOT NULL CHECK (revision >= 1),
    teeth         jsonb       NOT NULL CHECK (jsonb_typeof(teeth) = 'object'),
    changed_teeth text[]      NOT NULL DEFAULT '{}',
    visit_id      uuid        REFERENCES appointments (id) ON DELETE RESTRICT,
    saved_by      uuid        REFERENCES users (id) ON DELETE SET NULL,
    saved_at      timestamptz NOT NULL,
    -- two simultaneous saves of the same base revision: the second one violates this and is a conflict
    CONSTRAINT odontogram_revisions_uniq UNIQUE (facility_id, patient_id, revision)
);

CREATE FUNCTION odontogram_append_only() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% is append-only', TG_TABLE_NAME;
END;
$$;
CREATE TRIGGER odontogram_revisions_no_change BEFORE UPDATE OR DELETE ON odontogram_revisions
    FOR EACH ROW EXECUTE FUNCTION odontogram_append_only();
