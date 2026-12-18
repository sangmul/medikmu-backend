-- Immunization doses (#33). The schedule is code, not data; only doses given are stored. A mistaken row is voided, never
-- deleted. consent_id and lot_id are opaque uuids until the consent and vaccine stock modules exist.
CREATE TABLE immunization_doses (
    id                uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id       uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    patient_id        uuid        NOT NULL REFERENCES patients (id) ON DELETE RESTRICT,
    code              text        NOT NULL CHECK (code ~ '^[a-z0-9]{2,12}$'),
    custom_name       text        CHECK (custom_name IS NULL OR char_length(custom_name) BETWEEN 1 AND 80),
    given_on          date        NOT NULL,
    batch_no          text        NOT NULL CHECK (char_length(batch_no) BETWEEN 1 AND 60),
    expiry            date        NOT NULL,
    site              text        NOT NULL CHECK (site IN ('Left thigh', 'Right thigh', 'Left upper arm', 'Right upper arm', 'Oral')),
    vaccinator        text        NOT NULL CHECK (char_length(vaccinator) BETWEEN 1 AND 80),
    reaction_severity text        CHECK (reaction_severity IN ('Mild', 'Moderate', 'Severe')),
    reaction_note     text        CHECK (reaction_note IS NULL OR char_length(reaction_note) BETWEEN 3 AND 300),
    consent_id        uuid        NOT NULL,
    lot_id            uuid,
    void_at           timestamptz,
    void_by           uuid        REFERENCES users (id) ON DELETE RESTRICT,
    void_reason       text        CHECK (void_reason IS NULL OR char_length(void_reason) BETWEEN 3 AND 200),
    created_by        uuid        NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    created_at        timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT immunization_custom_chk CHECK ((code = 'custom') = (custom_name IS NOT NULL)),
    CONSTRAINT immunization_reaction_chk CHECK ((reaction_severity IS NULL) = (reaction_note IS NULL)),
    CONSTRAINT immunization_void_chk CHECK ((void_at IS NULL) = (void_by IS NULL) AND (void_at IS NULL) = (void_reason IS NULL))
);
CREATE UNIQUE INDEX immunization_one_dose_uidx ON immunization_doses (patient_id, code) WHERE void_at IS NULL AND code <> 'custom';
CREATE INDEX immunization_patient_idx ON immunization_doses (facility_id, patient_id, given_on);
