-- Radiology orders (#68) and operating-room cases (#68).

CREATE TABLE radiology_orders (
    id                 uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id        uuid NOT NULL REFERENCES facilities (id),
    admission_id       uuid REFERENCES admissions (id),
    patient_id         uuid REFERENCES patients (id),
    patient_name       text NOT NULL,
    bed_name           text NOT NULL DEFAULT '',
    exam_code          text NOT NULL,
    exam               text NOT NULL,
    modality           text NOT NULL CHECK (modality IN ('xray', 'ultrasound')),
    reason             text NOT NULL,
    ordered_by         uuid NOT NULL REFERENCES users (id),
    ordered_by_name    text NOT NULL,
    ordered_at         timestamptz NOT NULL,
    scheduled_at       timestamptz,
    status             text NOT NULL CHECK (status IN ('ordered', 'scheduled', 'waiting_for_report', 'reported')),
    pregnant           boolean NOT NULL DEFAULT false,
    pregnancy_override text NOT NULL DEFAULT '',
    taken_at           timestamptz,
    sent_at            timestamptz,
    report_text        text,
    report_by          text,
    report_at          timestamptz,
    critical           boolean NOT NULL DEFAULT false,
    phoned_to          text,
    CHECK (status <> 'reported' OR (report_text IS NOT NULL AND report_at IS NOT NULL AND sent_at IS NOT NULL))
);

CREATE INDEX radiology_orders_facility_idx ON radiology_orders (facility_id, ordered_at DESC, id DESC);
CREATE INDEX radiology_orders_admission_idx ON radiology_orders (facility_id, admission_id) WHERE admission_id IS NOT NULL;
-- The same exam is not ordered twice for a stay on the same local day until it is reported (the race-free duplicate_exam).
CREATE UNIQUE INDEX radiology_orders_duplicate ON radiology_orders
    (facility_id, admission_id, exam_code, ((COALESCE(scheduled_at, ordered_at) AT TIME ZONE 'Asia/Jakarta')::date))
    WHERE admission_id IS NOT NULL AND status <> 'reported';

CREATE TABLE surgery_cases (
    id                   uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id          uuid NOT NULL REFERENCES facilities (id),
    admission_id         uuid REFERENCES admissions (id),
    patient_name         text NOT NULL,
    age                  text NOT NULL DEFAULT '',
    operation            text NOT NULL,
    surgeon_id           uuid NOT NULL REFERENCES users (id),
    surgeon_name         text NOT NULL,
    anaesthetist_id      uuid REFERENCES users (id),
    anaesthetist_name    text NOT NULL DEFAULT '',
    anaesthesia          text NOT NULL CHECK (anaesthesia IN ('general', 'spinal', 'local', 'sedation')),
    asa                  smallint NOT NULL CHECK (asa BETWEEN 1 AND 5),
    room                 smallint NOT NULL CHECK (room IN (1, 2)),
    start_at             timestamptz NOT NULL,
    minutes              int NOT NULL CHECK (minutes BETWEEN 10 AND 480),
    ends_at              timestamptz NOT NULL,
    status               text NOT NULL CHECK (status IN ('planned', 'in_progress', 'done', 'cancelled', 'cannot_be_done')),
    refused_code         text NOT NULL DEFAULT '',
    note                 text NOT NULL DEFAULT '',
    scrub                text NOT NULL DEFAULT '',
    circulating          text NOT NULL DEFAULT '',
    started_at           timestamptz,
    done_at              timestamptz,
    created_by           uuid NOT NULL REFERENCES users (id),
    created_at           timestamptz NOT NULL DEFAULT now(),
    CHECK (ends_at > start_at),
    -- Two live cases never share an operating room at the same time, whatever the number of racing bookings.
    CONSTRAINT surgery_room_no_overlap EXCLUDE USING gist (
        facility_id WITH =, room WITH =, tstzrange(start_at, ends_at) WITH &&
    ) WHERE (status NOT IN ('cancelled', 'cannot_be_done'))
);

CREATE INDEX surgery_cases_facility_idx ON surgery_cases (facility_id, start_at, id);
CREATE INDEX surgery_cases_admission_idx ON surgery_cases (facility_id, admission_id) WHERE admission_id IS NOT NULL;

CREATE TABLE surgery_checks (
    case_id     uuid NOT NULL REFERENCES surgery_cases (id) ON DELETE CASCADE,
    facility_id uuid NOT NULL REFERENCES facilities (id),
    item        text NOT NULL CHECK (item IN ('consent', 'fasting', 'labs', 'anaesthesia', 'site', 'blood', 'sterile')),
    at          timestamptz NOT NULL,
    by_name     text NOT NULL,
    note        text NOT NULL DEFAULT '',
    PRIMARY KEY (case_id, item)
);
