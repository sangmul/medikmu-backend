-- Doctor schedule (Phase 2 #12): weekly working hours and leave. Additive.
-- Slots are computed from these rows (plus appointments, #13); they are never stored.

-- Needed for the leave exclusion constraint below (uuid equality inside a gist index). Also used by the
-- appointments overlap constraint in #13.
CREATE EXTENSION IF NOT EXISTS btree_gist;

-- Weekly hours of a doctor in a facility, in the facility time zone (facilities.timezone). A weekday without a
-- row is a day off; several ranges per weekday are allowed (lunch break). Overlaps are rejected by the service.
CREATE TABLE doctor_hours (
    id          uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id uuid        NOT NULL REFERENCES facilities (id) ON DELETE CASCADE,
    user_id     uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    weekday     smallint    NOT NULL CHECK (weekday BETWEEN 0 AND 6), -- 0 = Sunday ... 6 = Saturday (EXTRACT(DOW))
    start_time  time        NOT NULL,
    end_time    time        NOT NULL,
    room        text        CHECK (room IS NULL OR char_length(room) <= 100),
    created_at  timestamptz NOT NULL DEFAULT now(),
    CHECK (end_time > start_time)
);
CREATE INDEX doctor_hours_doctor_idx ON doctor_hours (facility_id, user_id, weekday, start_time);

-- Time off. Both dates are inclusive civil dates in the facility time zone. A doctor cannot have overlapping
-- leave in the same facility (the service reports the clash; the constraint is the race-proof backstop).
CREATE TABLE doctor_leaves (
    id          uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id uuid        NOT NULL REFERENCES facilities (id) ON DELETE CASCADE,
    user_id     uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    from_date   date        NOT NULL,
    to_date     date        NOT NULL,
    type        text        NOT NULL CHECK (type IN ('annual', 'sick', 'training', 'other')),
    note        text        NOT NULL DEFAULT '' CHECK (char_length(note) <= 500),
    created_by  uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    CHECK (to_date >= from_date),
    CHECK (to_date - from_date < 366),
    CONSTRAINT doctor_leaves_no_overlap EXCLUDE USING gist (
        facility_id WITH =, user_id WITH =, daterange(from_date, to_date, '[]') WITH &&)
);
CREATE INDEX doctor_leaves_doctor_idx ON doctor_leaves (facility_id, user_id, to_date);
