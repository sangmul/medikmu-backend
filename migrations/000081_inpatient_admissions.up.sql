-- Inpatient admissions and the chart (Phase 5 #65). Facility scoped; every table holds medical data.
-- Names of staff are copied as text so a chart still reads the same after a staff member leaves.
CREATE TABLE admission_counters (
    facility_id uuid   NOT NULL REFERENCES facilities (id) ON DELETE CASCADE,
    year        int    NOT NULL,
    last_seq    bigint NOT NULL DEFAULT 0,
    PRIMARY KEY (facility_id, year)
);

CREATE TABLE admissions (
    id               uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id      uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    number           text        NOT NULL,
    patient_id       uuid        REFERENCES patients (id) ON DELETE RESTRICT,
    name             text        NOT NULL,
    age_label        text        NOT NULL,
    sex              text        NOT NULL CHECK (sex IN ('M', 'F')),
    admitted_at      timestamptz NOT NULL DEFAULT now(),
    source           text        NOT NULL CHECK (source IN ('outpatient_visit', 'emergency_room', 'referred_by_another_facility', 'direct')),
    source_ref       uuid,
    diagnosis        text        NOT NULL,
    doctor_user_id   uuid        REFERENCES users (id) ON DELETE SET NULL,
    doctor_name      text        NOT NULL,
    bed_id           uuid        REFERENCES beds (id) ON DELETE SET NULL,
    bed_name         text        NOT NULL,
    bed_ward         text        NOT NULL,
    status           text        NOT NULL DEFAULT 'admitted' CHECK (status IN ('admitted', 'discharged')),
    discharged_at    timestamptz,
    discharge_note   text,
    discharge_today  boolean     NOT NULL DEFAULT false,
    eating_walking   boolean     NOT NULL DEFAULT false,
    sep              text,
    bpjs_package     bigint      CHECK (bpjs_package >= 0),
    admitted_by      uuid        REFERENCES users (id) ON DELETE SET NULL,
    admitted_by_name text        NOT NULL,
    created_at       timestamptz NOT NULL DEFAULT now(),
    UNIQUE (facility_id, number),
    CHECK ((status = 'admitted') = (discharged_at IS NULL))
);
-- One active stay per bed and per registered patient, enforced by the database.
CREATE UNIQUE INDEX admissions_active_bed ON admissions (facility_id, bed_id) WHERE status = 'admitted';
CREATE UNIQUE INDEX admissions_active_patient ON admissions (facility_id, patient_id) WHERE status = 'admitted' AND patient_id IS NOT NULL;
CREATE INDEX admissions_facility_status ON admissions (facility_id, status, admitted_at DESC, id DESC);
CREATE INDEX admissions_patient ON admissions (facility_id, patient_id) WHERE patient_id IS NOT NULL;

CREATE TABLE admission_moves (
    id           uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id  uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    admission_id uuid        NOT NULL REFERENCES admissions (id) ON DELETE CASCADE,
    from_bed     text        NOT NULL,
    to_bed       text        NOT NULL,
    reason       text        NOT NULL DEFAULT '',
    at           timestamptz NOT NULL DEFAULT now(),
    by_user      uuid        REFERENCES users (id) ON DELETE SET NULL,
    by_name      text        NOT NULL
);
CREATE INDEX admission_moves_admission ON admission_moves (admission_id, at);

CREATE TABLE admission_vitals (
    id           uuid         PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id  uuid         NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    admission_id uuid         NOT NULL REFERENCES admissions (id) ON DELETE CASCADE,
    at           timestamptz  NOT NULL DEFAULT now(),
    by_user      uuid         REFERENCES users (id) ON DELETE SET NULL,
    by_name      text         NOT NULL,
    temp         numeric(4,1) CHECK (temp BETWEEN 30 AND 43),
    hr           int          CHECK (hr BETWEEN 20 AND 250),
    rr           int          CHECK (rr BETWEEN 4 AND 80),
    spo2         int          CHECK (spo2 BETWEEN 30 AND 100),
    bp_sys       int,
    bp_dia       int,
    gcs          int          CHECK (gcs BETWEEN 3 AND 15),
    note         text,
    CHECK ((bp_sys IS NULL) = (bp_dia IS NULL)),
    CHECK (bp_sys IS NULL OR bp_sys > bp_dia)
);
CREATE INDEX admission_vitals_admission ON admission_vitals (admission_id, at, id);

CREATE TABLE admission_events (
    id           bigserial   PRIMARY KEY,
    facility_id  uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    admission_id uuid        NOT NULL REFERENCES admissions (id) ON DELETE CASCADE,
    at           timestamptz NOT NULL DEFAULT now(),
    by_name      text        NOT NULL,
    text         text        NOT NULL
);
CREATE INDEX admission_events_admission ON admission_events (admission_id, at, id);
-- The timeline is append-only.
CREATE FUNCTION admission_events_append_only() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' AND NOT EXISTS (SELECT 1 FROM admissions WHERE id = OLD.admission_id) THEN
        RETURN OLD; -- the cascade of a deleted admission
    END IF;
    RAISE EXCEPTION 'admission_events is append-only';
END $$;
CREATE TRIGGER admission_events_no_change BEFORE UPDATE OR DELETE ON admission_events FOR EACH ROW EXECUTE FUNCTION admission_events_append_only();

CREATE TABLE admission_orders (
    id              uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id     uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    admission_id    uuid        NOT NULL REFERENCES admissions (id) ON DELETE CASCADE,
    kind            text        NOT NULL CHECK (kind IN ('investigation', 'diet', 'oxygen', 'nursing', 'other')),
    label           text        NOT NULL,
    detail          text,
    at              timestamptz NOT NULL DEFAULT now(),
    by_user         uuid        REFERENCES users (id) ON DELETE SET NULL,
    by_name         text        NOT NULL,
    done_at         timestamptz,
    done_by_name    text,
    result          text,
    stopped_at      timestamptz,
    stopped_by_name text,
    CHECK (done_at IS NULL OR stopped_at IS NULL)
);
CREATE INDEX admission_orders_admission ON admission_orders (admission_id, at, id);

CREATE TABLE admission_rounds (
    id           uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id  uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    admission_id uuid        NOT NULL REFERENCES admissions (id) ON DELETE CASCADE,
    date         date        NOT NULL,
    day          int         NOT NULL,
    started_at   timestamptz NOT NULL DEFAULT now(),
    by_user      uuid        REFERENCES users (id) ON DELETE SET NULL,
    by_name      text        NOT NULL,
    s            text        NOT NULL DEFAULT '',
    o            text        NOT NULL DEFAULT '',
    a            text        NOT NULL DEFAULT '',
    p            text        NOT NULL DEFAULT '',
    orders       text[]      NOT NULL DEFAULT '{}',
    status       text        NOT NULL DEFAULT 'draft' CHECK (status IN ('draft', 'signed')),
    signed_at    timestamptz,
    UNIQUE (admission_id, date),
    CHECK ((status = 'signed') = (signed_at IS NOT NULL))
);

CREATE TABLE round_addenda (
    id          uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    round_id    uuid        NOT NULL REFERENCES admission_rounds (id) ON DELETE CASCADE,
    at          timestamptz NOT NULL DEFAULT now(),
    by_name     text        NOT NULL,
    text        text        NOT NULL
);
CREATE INDEX round_addenda_round ON round_addenda (round_id, at);
