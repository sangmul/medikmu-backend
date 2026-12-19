-- Duty roster (#69): weekly doctor shifts and swap or day-off requests.

CREATE TABLE roster_shifts (
    id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id    uuid NOT NULL REFERENCES facilities (id),
    shift_date     date NOT NULL,
    shift          text NOT NULL CHECK (shift IN ('morning', 'afternoon', 'night')),
    doctor_user_id uuid NOT NULL REFERENCES users (id),
    doctor_name    text NOT NULL,
    specialty      text NOT NULL DEFAULT '',
    role           text NOT NULL CHECK (role IN ('doctor_on_duty', 'surgeon_on_call', 'anaesthetist_on_call', 'clinic_doctor')),
    phone          text NOT NULL DEFAULT '',
    created_by     uuid NOT NULL REFERENCES users (id),
    created_at     timestamptz NOT NULL DEFAULT now(),
    UNIQUE (facility_id, shift_date, shift, doctor_user_id)
);

CREATE INDEX roster_shifts_range_idx ON roster_shifts (facility_id, shift_date);

CREATE TABLE roster_swaps (
    id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id    uuid NOT NULL REFERENCES facilities (id),
    kind           text NOT NULL CHECK (kind IN ('swap', 'off')),
    requester_id   uuid NOT NULL REFERENCES users (id),
    requester_name text NOT NULL,
    cover_id       uuid REFERENCES users (id),
    cover_name     text NOT NULL DEFAULT '',
    shift_date     date NOT NULL,
    shift          text CHECK (shift IN ('morning', 'afternoon', 'night')),
    reason         text NOT NULL,
    status         text NOT NULL CHECK (status IN ('waiting_colleague', 'waiting', 'approved', 'declined')),
    note           text NOT NULL DEFAULT '',
    created_at     timestamptz NOT NULL DEFAULT now(),
    decided_by     uuid REFERENCES users (id),
    CHECK ((kind = 'swap') = (shift IS NOT NULL)),
    CHECK (kind = 'off' OR cover_id IS NOT NULL)
);

CREATE INDEX roster_swaps_range_idx ON roster_swaps (facility_id, shift_date);
