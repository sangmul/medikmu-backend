-- Patient app medicines (#31). Dose schedules are derived from the prescription lines when read, so only what the
-- patient produces is stored: which doses were taken, the reminder setting and refill requests.

-- Taken doses. item_id and prescription_id are ids of the prescriptions module (no foreign key across modules); a dose is
-- identified by its line, local date and time. The log is the patient's own data and is not audited per toggle.
CREATE TABLE medication_dose_logs (
    id               uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    family_member_id uuid        NOT NULL REFERENCES family_members (id) ON DELETE CASCADE,
    user_id          uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    prescription_id  uuid        NOT NULL,
    item_id          uuid        NOT NULL,
    dose_date        date        NOT NULL,
    dose_time        text        NOT NULL CHECK (dose_time ~ '^[0-2][0-9]:[0-5][0-9]$'),
    taken_at         timestamptz NOT NULL,
    created_at       timestamptz NOT NULL DEFAULT now(),
    UNIQUE (family_member_id, item_id, dose_date, dose_time)
);
CREATE INDEX medication_dose_logs_day_idx ON medication_dose_logs (family_member_id, dose_date);

CREATE TABLE medication_reminders (
    family_member_id uuid        PRIMARY KEY REFERENCES family_members (id) ON DELETE CASCADE,
    user_id          uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    enabled          boolean     NOT NULL,
    lead_minutes     smallint    NOT NULL CHECK (lead_minutes BETWEEN 0 AND 120),
    updated_at       timestamptz NOT NULL DEFAULT now()
);

-- Refill requests land in the prescribing clinic (tenant-owned: facility_id). One open request per prescription.
CREATE TABLE refill_requests (
    id               uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id      uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    prescription_id  uuid        NOT NULL,
    patient_id       uuid        NOT NULL REFERENCES patients (id) ON DELETE RESTRICT,
    family_member_id uuid        NOT NULL REFERENCES family_members (id) ON DELETE CASCADE,
    user_id          uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    note             text        NOT NULL DEFAULT '' CHECK (char_length(note) <= 500),
    pharmacy_pickup  boolean     NOT NULL DEFAULT false,
    status           text        NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'approved', 'declined', 'cancelled')),
    created_at       timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX refill_requests_open_uidx ON refill_requests (prescription_id) WHERE status = 'pending';
CREATE INDEX refill_requests_inbox_idx ON refill_requests (facility_id, status, created_at DESC);

-- Medicines that cannot be refilled from the app (narcotics and psychotropics). The catalog seeds none: the clinic
-- marks them.
ALTER TABLE medicines ADD COLUMN controlled boolean NOT NULL DEFAULT false;
