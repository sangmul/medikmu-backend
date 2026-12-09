-- Appointments (Phase 2 #13): the calendar of visits, their status history, and idempotency keys for POSTs.
-- Additive. btree_gist is already installed by 000016; repeated here so this file stands on its own.
CREATE EXTENSION IF NOT EXISTS btree_gist;

-- ends_at is generated from starts_at + minutes. timestamptz + interval is only STABLE in Postgres (day and month
-- intervals depend on the session time zone), which a generated column rejects; minutes never do, so this wrapper
-- is truly immutable.
CREATE FUNCTION appointment_end(starts_at timestamptz, minutes integer) RETURNS timestamptz
    LANGUAGE sql IMMUTABLE PARALLEL SAFE
    AS $$ SELECT starts_at + minutes * interval '1 minute' $$;

CREATE TABLE appointments (
    id                 uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id        uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    doctor_user_id     uuid        NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    -- Exactly one of patient_id (a registered patient) and requested_patient (a snapshot from the patient app,
    -- copied at booking time; the patients row is created at check-in) is set, except for open blocks (neither).
    patient_id         uuid        REFERENCES patients (id) ON DELETE RESTRICT,
    requested_patient  jsonb,
    booked_by_user_id  uuid        REFERENCES users (id) ON DELETE SET NULL,
    family_member_id   uuid        REFERENCES family_members (id) ON DELETE SET NULL,
    starts_at          timestamptz NOT NULL,
    minutes            integer     NOT NULL CHECK (minutes BETWEEN 10 AND 240),
    ends_at            timestamptz GENERATED ALWAYS AS (appointment_end(starts_at, minutes)) STORED,
    kind               text        NOT NULL DEFAULT 'inperson' CHECK (kind IN ('inperson', 'new', 'open')),
    visit_type         text        NOT NULL DEFAULT 'inperson' CHECK (visit_type IN ('inperson', 'video')),
    status             text        NOT NULL DEFAULT 'booked' CHECK (status IN
                           ('booked', 'waiting', 'in_room', 'at_lab', 'back_from_lab', 'done', 'cancelled', 'no_show')),
    reason             text        NOT NULL DEFAULT '' CHECK (char_length(reason) <= 200),
    note               text        NOT NULL DEFAULT '' CHECK (char_length(note) <= 500),
    room               text        CHECK (room IS NULL OR char_length(room) <= 100),
    booking_code       text,
    source             text        NOT NULL DEFAULT 'staff' CHECK (source IN ('staff', 'booking', 'request')),
    reminder_requested boolean     NOT NULL DEFAULT false, -- stored only; sending WhatsApp needs a provider (post-MVP)
    checked_in_at      timestamptz,
    called_at          timestamptz,
    call_count         integer     NOT NULL DEFAULT 0,
    in_room_at         timestamptz,
    completed_at       timestamptz,
    cancelled_at       timestamptz,
    cancel_reason      text        CHECK (cancel_reason IS NULL OR char_length(cancel_reason) <= 200),
    created_by         uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at         timestamptz NOT NULL DEFAULT now(),
    updated_at         timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT appointments_who_chk CHECK (
        (kind = 'open' AND patient_id IS NULL AND requested_patient IS NULL)
        OR (kind <> 'open' AND (patient_id IS NOT NULL OR requested_patient IS NOT NULL))),
    -- The overlap invariant lives in the database so two requests can never take the same time, under any
    -- concurrency. facility_id is part of it: a person can be a doctor in two facilities, and one facility must
    -- never learn (through a conflict) that the doctor is busy in another. Open blocks and finished-without-visit
    -- statuses do not occupy time. A 23P01 violation is reported as 409 slot_taken.
    CONSTRAINT appointments_no_overlap EXCLUDE USING gist (
        facility_id WITH =, doctor_user_id WITH =, tstzrange(starts_at, ends_at) WITH &&)
        WHERE (status NOT IN ('cancelled', 'no_show') AND kind <> 'open')
);

CREATE UNIQUE INDEX appointments_booking_code_uidx ON appointments (facility_id, booking_code) WHERE booking_code IS NOT NULL;
CREATE INDEX appointments_facility_starts_idx ON appointments (facility_id, starts_at);
CREATE INDEX appointments_doctor_starts_idx ON appointments (facility_id, doctor_user_id, starts_at);
CREATE INDEX appointments_patient_starts_idx ON appointments (facility_id, patient_id, starts_at DESC) WHERE patient_id IS NOT NULL;

-- One row per status the appointment entered: written on create and on every status change.
CREATE TABLE appointment_events (
    id             uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id    uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    appointment_id uuid        NOT NULL REFERENCES appointments (id) ON DELETE CASCADE,
    status         text        NOT NULL CHECK (status IN
                       ('booked', 'waiting', 'in_room', 'at_lab', 'back_from_lab', 'done', 'cancelled', 'no_show')),
    at             timestamptz NOT NULL DEFAULT now(),
    actor_id       uuid        REFERENCES users (id) ON DELETE SET NULL,
    note           text        NOT NULL DEFAULT ''
);
CREATE INDEX appointment_events_appt_idx ON appointment_events (facility_id, appointment_id, at);

-- Idempotency-Key bookkeeping (docs/api-conventions.md): scope = user + method + path, kept 24 hours.
-- Only the response of a successful request is stored (completed_at set); a failed request releases its key.
CREATE TABLE idempotency_keys (
    user_id       uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    method        text        NOT NULL,
    path          text        NOT NULL,
    key           text        NOT NULL CHECK (char_length(key) BETWEEN 1 AND 64),
    facility_id   uuid        REFERENCES facilities (id) ON DELETE CASCADE, -- the caller's active facility, if any
    request_hash  text        NOT NULL,
    status_code   integer,
    content_type  text,
    location      text,
    response_body bytea,
    created_at    timestamptz NOT NULL DEFAULT now(),
    completed_at  timestamptz,
    PRIMARY KEY (user_id, method, path, key)
);
CREATE INDEX idempotency_keys_created_idx ON idempotency_keys (created_at);
