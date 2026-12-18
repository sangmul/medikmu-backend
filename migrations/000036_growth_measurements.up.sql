-- Growth measurements (#32). Z-scores are computed on read, so only what was measured is stored. A mistaken row is voided,
-- never deleted or edited; one live measurement per child per day.
CREATE TABLE growth_measurements (
    id          uuid         PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id uuid         NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    patient_id  uuid         NOT NULL REFERENCES patients (id) ON DELETE RESTRICT,
    measured_on date         NOT NULL,
    age_days    integer      NOT NULL CHECK (age_days BETWEEN 0 AND 1856),
    weight_kg   numeric(5,2) CHECK (weight_kg IS NULL OR weight_kg BETWEEN 0.5 AND 30),
    length_cm   numeric(4,1) CHECK (length_cm IS NULL OR length_cm BETWEEN 35 AND 130),
    head_cm     numeric(4,1) CHECK (head_cm IS NULL OR head_cm BETWEEN 25 AND 60),
    lying       boolean      NOT NULL DEFAULT false,
    note        text         NOT NULL DEFAULT '' CHECK (char_length(note) <= 200),
    recorded_by uuid         NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    recorded_at timestamptz  NOT NULL DEFAULT now(),
    void_at     timestamptz,
    void_by     uuid         REFERENCES users (id) ON DELETE RESTRICT,
    void_reason text         CHECK (void_reason IS NULL OR char_length(void_reason) BETWEEN 3 AND 200),
    CONSTRAINT growth_measured_chk CHECK (weight_kg IS NOT NULL OR length_cm IS NOT NULL OR head_cm IS NOT NULL),
    CONSTRAINT growth_void_chk CHECK ((void_at IS NULL) = (void_by IS NULL) AND (void_at IS NULL) = (void_reason IS NULL))
);
CREATE UNIQUE INDEX growth_one_per_day_uidx ON growth_measurements (patient_id, measured_on) WHERE void_at IS NULL;
CREATE INDEX growth_patient_idx ON growth_measurements (facility_id, patient_id, measured_on);
