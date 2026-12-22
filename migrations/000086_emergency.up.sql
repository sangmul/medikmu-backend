-- Emergency room (#70): arrivals with a triage level, the queue, readings, notes and observation beds.

CREATE TABLE er_case_counters (
    facility_id uuid NOT NULL REFERENCES facilities (id),
    year        int  NOT NULL,
    last_seq    int  NOT NULL,
    PRIMARY KEY (facility_id, year)
);

CREATE TABLE er_beds (
    facility_id uuid NOT NULL REFERENCES facilities (id),
    name        text NOT NULL,
    PRIMARY KEY (facility_id, name)
);

CREATE TABLE er_cases (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id   uuid NOT NULL REFERENCES facilities (id),
    number        text NOT NULL,
    patient_id    uuid REFERENCES patients (id),
    name          text NOT NULL,
    age           text NOT NULL DEFAULT '',
    sex           text NOT NULL CHECK (sex IN ('F', 'M', 'unknown')),
    arrived_at    timestamptz NOT NULL,
    arrival       text NOT NULL CHECK (arrival IN ('walk_in', 'ambulance', 'referred_by_another_facility', 'brought_by_police')),
    complaint     text NOT NULL,
    triage        int  NOT NULL CHECK (triage BETWEEN 1 AND 5),
    status        text NOT NULL CHECK (status IN ('waiting', 'in_treatment', 'observation', 'discharged', 'referred')),
    seen_at       timestamptz,
    attended_by   uuid REFERENCES users (id),
    attended_name text NOT NULL DEFAULT '',
    bed           text,
    obs_started_at timestamptz,
    review_at     timestamptz,
    closed_at     timestamptz,
    outcome_kind  text CHECK (outcome_kind IN ('discharged', 'referred')),
    outcome_text  text NOT NULL DEFAULT '',
    destination   text NOT NULL DEFAULT '',
    transport     text NOT NULL DEFAULT '',
    created_by    uuid NOT NULL REFERENCES users (id),
    created_at    timestamptz NOT NULL DEFAULT now(),
    UNIQUE (facility_id, number),
    CHECK ((status = 'observation') = (bed IS NOT NULL))
);

-- The queue: waiting cases most urgent first, then longest waiting.
CREATE INDEX er_cases_queue_idx ON er_cases (facility_id, status, triage, arrived_at);
CREATE INDEX er_cases_arrived_idx ON er_cases (facility_id, arrived_at DESC);
-- One case per observation bed at a time: the database refuses the second one.
CREATE UNIQUE INDEX er_cases_bed_taken ON er_cases (facility_id, bed) WHERE status = 'observation';

CREATE TABLE er_readings (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    case_id     uuid NOT NULL REFERENCES er_cases (id),
    facility_id uuid NOT NULL REFERENCES facilities (id),
    at          timestamptz NOT NULL,
    by_name     text NOT NULL,
    temp        numeric(4, 1),
    hr          int,
    rr          int,
    spo2        int,
    bp_sys      int,
    bp_dia      int,
    gcs         int,
    note        text NOT NULL DEFAULT ''
);

CREATE INDEX er_readings_case_idx ON er_readings (case_id, at);

-- Append-only: the application never updates or deletes a note.
CREATE TABLE er_notes (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    case_id     uuid NOT NULL REFERENCES er_cases (id),
    facility_id uuid NOT NULL REFERENCES facilities (id),
    at          timestamptz NOT NULL,
    by_name     text NOT NULL,
    text        text NOT NULL
);

CREATE INDEX er_notes_case_idx ON er_notes (case_id, at);
