-- Discharge and the stay's bill (Phase 5 #67).
-- 1) Billing: a bill is no longer only for an appointment. visit_id now holds the id of whatever the bill is for and visit_ref_type says what
--    ('visit', 'admission', or 'er_case' for the emergency issue). The foreign key to appointments goes away (the types differ) and
--    patient_id may be empty for a patient who is not registered. Existing rows are visits.
ALTER TABLE bills DROP CONSTRAINT bills_visit_id_fkey;
ALTER TABLE bills ADD COLUMN visit_ref_type text NOT NULL DEFAULT 'visit' CHECK (visit_ref_type IN ('visit', 'admission', 'er_case'));
ALTER TABLE bills ALTER COLUMN patient_id DROP NOT NULL;

-- 2) How many stay days have a room-and-nursing charge.
ALTER TABLE admissions ADD COLUMN charged_days int NOT NULL DEFAULT 0 CHECK (charged_days >= 0);
-- Whether the patient paid through BPJS when admitted (a snapshot: the stay's bill marks its lines covered from it).
ALTER TABLE admissions ADD COLUMN bpjs boolean NOT NULL DEFAULT false;

-- 3) The discharge file of an admission: the summary, the checklist ticks and the follow-up visit.
CREATE TABLE admission_discharge (
    admission_id             uuid        PRIMARY KEY REFERENCES admissions (id) ON DELETE CASCADE,
    facility_id              uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    diagnosis                text        NOT NULL DEFAULT '',
    condition                text        NOT NULL DEFAULT '',
    done                     text        NOT NULL DEFAULT '',
    advice                   text        NOT NULL DEFAULT '',
    home_meds                jsonb       NOT NULL DEFAULT '[]',
    follow_up_at             timestamptz,
    follow_up_doctor_user_id uuid        REFERENCES users (id) ON DELETE SET NULL,
    follow_up_doctor_name    text,
    follow_up_note           text,
    signed_at                timestamptz,
    signed_by                text,
    meds_prepared_at         timestamptz,
    meds_prepared_by         text,
    explained_at             timestamptz,
    explained_by             text,
    belongings_at            timestamptz,
    belongings_by            text,
    left_at                  timestamptz,
    left_by                  text,
    updated_at               timestamptz NOT NULL DEFAULT now()
);
