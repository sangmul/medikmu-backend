-- Maternal-child care (#34): pregnancies, antenatal (ANC), postnatal (KF) and neonatal (KN) visits and birth care. Weeks,
-- due date, trimester, windows and states are computed on read, never stored. A pregnancy belongs to the facility that booked
-- it; a baby is followed under the mother's delivery record.
CREATE TABLE pregnancies (
    id                      uuid         PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id             uuid         NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    patient_id              uuid         NOT NULL REFERENCES patients (id) ON DELETE RESTRICT,
    lmp                     date         NOT NULL,
    gravida                 int          NOT NULL CHECK (gravida BETWEEN 1 AND 20),
    para                    int          NOT NULL CHECK (para BETWEEN 0 AND 19),
    risks                   text[]       NOT NULL DEFAULT '{}',
    pre_pregnancy_weight_kg numeric(5,1) CHECK (pre_pregnancy_weight_kg IS NULL OR pre_pregnancy_weight_kg BETWEEN 25 AND 200),
    height_cm               numeric(4,1) CHECK (height_cm IS NULL OR height_cm BETWEEN 100 AND 220),
    status                  text         NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'delivered', 'ended')),
    outcome_date            date,
    outcome_kind            text         CHECK (outcome_kind IN ('Live birth, normal', 'Live birth, caesarean', 'Stillbirth', 'Miscarriage', 'Referred, outcome not known')),
    outcome_note            text         CHECK (outcome_note IS NULL OR char_length(outcome_note) <= 300),
    created_by              uuid         NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    created_at              timestamptz  NOT NULL DEFAULT now(),
    updated_at              timestamptz  NOT NULL DEFAULT now(),
    CONSTRAINT pregnancies_para_chk CHECK (para < gravida),
    CONSTRAINT pregnancies_outcome_chk CHECK ((status = 'active') = (outcome_date IS NULL AND outcome_kind IS NULL))
);
CREATE UNIQUE INDEX pregnancies_one_active_uidx ON pregnancies (patient_id) WHERE status = 'active';
CREATE INDEX pregnancies_patient_idx ON pregnancies (facility_id, patient_id, created_at DESC);

CREATE TABLE anc_visits (
    id            uuid         PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id   uuid         NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    pregnancy_id  uuid         NOT NULL REFERENCES pregnancies (id) ON DELETE RESTRICT,
    patient_id    uuid         NOT NULL REFERENCES patients (id) ON DELETE RESTRICT,
    visit_date    date         NOT NULL,
    weeks         int          NOT NULL CHECK (weeks >= 0),
    weight_kg     numeric(5,1) CHECK (weight_kg IS NULL OR weight_kg BETWEEN 25 AND 200),
    bp_sys        int          CHECK (bp_sys IS NULL OR bp_sys BETWEEN 50 AND 300),
    bp_dia        int          CHECK (bp_dia IS NULL OR bp_dia BETWEEN 20 AND 200),
    lila_cm       numeric(4,1) CHECK (lila_cm IS NULL OR lila_cm BETWEEN 10 AND 50),
    fundal_cm     numeric(4,1) CHECK (fundal_cm IS NULL OR fundal_cm BETWEEN 5 AND 60),
    fhr           int          CHECK (fhr IS NULL OR fhr BETWEEN 40 AND 240),
    hb            numeric(3,1) CHECK (hb IS NULL OR hb BETWEEN 2 AND 20),
    td            boolean      NOT NULL DEFAULT false,
    checks        jsonb        NOT NULL DEFAULT '[]',
    note          text         NOT NULL DEFAULT '' CHECK (char_length(note) <= 300),
    shared_note   text         CHECK (shared_note IS NULL OR char_length(shared_note) <= 300),
    created_by    uuid         NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    created_at    timestamptz  NOT NULL DEFAULT now(),
    CONSTRAINT anc_bp_pair_chk CHECK ((bp_sys IS NULL) = (bp_dia IS NULL))
);
CREATE INDEX anc_visits_pregnancy_idx ON anc_visits (pregnancy_id, visit_date);

CREATE TABLE postnatal_visits (
    id            uuid         PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id   uuid         NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    pregnancy_id  uuid         NOT NULL REFERENCES pregnancies (id) ON DELETE RESTRICT,
    patient_id    uuid         NOT NULL REFERENCES patients (id) ON DELETE RESTRICT,
    visit_date    date         NOT NULL,
    kf            text         NOT NULL CHECK (kf IN ('KF1', 'KF2', 'KF3', 'KF4')),
    bp_sys        int          NOT NULL CHECK (bp_sys BETWEEN 50 AND 300),
    bp_dia        int          NOT NULL CHECK (bp_dia BETWEEN 20 AND 200),
    temp_c        numeric(3,1) CHECK (temp_c IS NULL OR temp_c BETWEEN 34 AND 42),
    lochia        text         NOT NULL CHECK (lochia IN ('Normal', 'Heavy', 'Foul smelling')),
    fundus        text         NOT NULL CHECK (fundus IN ('Firm', 'Soft')),
    feeding       text         NOT NULL CHECK (feeding IN ('Breast milk only', 'Breast milk and formula', 'Formula only')),
    vitamin_a     boolean      NOT NULL DEFAULT false,
    family_planning text       CHECK (family_planning IS NULL OR char_length(family_planning) BETWEEN 1 AND 60),
    signs         text[]       NOT NULL DEFAULT '{}',
    note          text         NOT NULL DEFAULT '' CHECK (char_length(note) <= 300),
    created_by    uuid         NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    created_at    timestamptz  NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX postnatal_one_per_day_uidx ON postnatal_visits (pregnancy_id, visit_date);

CREATE TABLE neonatal_visits (
    id              uuid         PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id     uuid         NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    pregnancy_id    uuid         NOT NULL REFERENCES pregnancies (id) ON DELETE RESTRICT,
    patient_id      uuid         NOT NULL REFERENCES patients (id) ON DELETE RESTRICT,
    visit_date      date         NOT NULL,
    kn              text         NOT NULL CHECK (kn IN ('KN1', 'KN2', 'KN3')),
    weight_g        int          CHECK (weight_g IS NULL OR weight_g BETWEEN 500 AND 6000),
    length_cm       numeric(4,1) CHECK (length_cm IS NULL OR length_cm BETWEEN 30 AND 70),
    head_cm         numeric(4,1) CHECK (head_cm IS NULL OR head_cm BETWEEN 25 AND 45),
    temp_c          numeric(3,1) CHECK (temp_c IS NULL OR temp_c BETWEEN 33 AND 42),
    breaths_per_min int          CHECK (breaths_per_min IS NULL OR breaths_per_min BETWEEN 10 AND 120),
    feeding         text         NOT NULL CHECK (feeding IN ('Breast milk only', 'Breast milk and formula', 'Formula only')),
    cord            text         NOT NULL CHECK (cord IN ('Dry', 'Moist', 'Red or discharging')),
    signs           text[]       NOT NULL DEFAULT '{}',
    counselled      boolean      NOT NULL DEFAULT false,
    given_now       text[]       NOT NULL DEFAULT '{}',
    referred        boolean      NOT NULL DEFAULT false,
    note            text         NOT NULL DEFAULT '' CHECK (char_length(note) <= 300),
    created_by      uuid         NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    created_at      timestamptz  NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX neonatal_one_per_day_uidx ON neonatal_visits (pregnancy_id, visit_date);

-- Care at birth, one row per pregnancy (saved again to correct it). birth_* are the baby's measurements at birth.
CREATE TABLE birth_care_records (
    pregnancy_id    uuid         PRIMARY KEY REFERENCES pregnancies (id) ON DELETE RESTRICT,
    facility_id     uuid         NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    patient_id      uuid         NOT NULL REFERENCES patients (id) ON DELETE RESTRICT,
    care_date       date         NOT NULL,
    done            jsonb        NOT NULL,
    hepb0_batch_no  text         CHECK (hepb0_batch_no IS NULL OR char_length(hepb0_batch_no) BETWEEN 1 AND 60),
    birth_weight_g  int          CHECK (birth_weight_g IS NULL OR birth_weight_g BETWEEN 300 AND 6500),
    birth_length_cm numeric(4,1) CHECK (birth_length_cm IS NULL OR birth_length_cm BETWEEN 30 AND 70),
    birth_head_cm   numeric(4,1) CHECK (birth_head_cm IS NULL OR birth_head_cm BETWEEN 25 AND 45),
    screenings      jsonb        NOT NULL DEFAULT '{}',
    note            text         NOT NULL DEFAULT '' CHECK (char_length(note) <= 300),
    saved_by        uuid         NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    saved_at        timestamptz  NOT NULL DEFAULT now()
);
