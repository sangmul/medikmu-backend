-- Inpatient capacity (Phase 5 #64): the facility's inpatient switch and its beds. Facility scoped.
-- Admissions (#65) point at beds; a bed is never deleted while a stay holds it.
CREATE TABLE inpatient_settings (
    facility_id              uuid        PRIMARY KEY REFERENCES facilities (id) ON DELETE CASCADE,
    inpatient_enabled        boolean     NOT NULL DEFAULT false,
    on_duty_doctor_confirmed boolean     NOT NULL DEFAULT false,
    bed_count                int         NOT NULL DEFAULT 0 CHECK (bed_count BETWEEN 0 AND 30),
    major_surgery_enabled    boolean     NOT NULL DEFAULT false,
    updated_by               uuid        REFERENCES users (id) ON DELETE SET NULL,
    updated_at               timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE beds (
    id           uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id  uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    name         text        NOT NULL,
    ward         text        NOT NULL CHECK (ward IN ('A', 'B', 'C')),
    ordinal      int         NOT NULL CHECK (ordinal BETWEEN 0 AND 29),
    status       text        NOT NULL DEFAULT 'available' CHECK (status IN ('available', 'occupied', 'cleaning', 'out_of_service')),
    reason       text,
    status_since timestamptz NOT NULL DEFAULT now(),
    created_at   timestamptz NOT NULL DEFAULT now(),
    UNIQUE (facility_id, name),
    UNIQUE (facility_id, ordinal)
);
CREATE INDEX beds_facility_status ON beds (facility_id, status);
