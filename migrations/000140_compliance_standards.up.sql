-- Clinic standards inputs (#50): the manager's profile and the clinic's papers. Permits live in practitioner_credentials.
CREATE TABLE clinic_compliance_profile (
    facility_id     uuid PRIMARY KEY REFERENCES facilities (id) ON DELETE CASCADE,
    dental          boolean     NOT NULL DEFAULT false,
    inpatient       boolean     NOT NULL DEFAULT false,
    beds            integer     NOT NULL DEFAULT 0 CHECK (beds BETWEEN 0 AND 2000),
    delivery        boolean     NOT NULL DEFAULT false,
    lab             boolean     NOT NULL DEFAULT false,
    surgery         text        NOT NULL DEFAULT 'none' CHECK (surgery IN ('none', 'minor', 'major')),
    hours_24        boolean     NOT NULL DEFAULT false,
    on_duty_doctor  boolean     NOT NULL DEFAULT false,
    ops_lead        text        NOT NULL DEFAULT '',
    waste_mou_until date,
    permit_date     date,
    nutritionists   integer     NOT NULL DEFAULT 0 CHECK (nutritionists BETWEEN 0 AND 999),
    lab_techs       integer     NOT NULL DEFAULT 0 CHECK (lab_techs BETWEEN 0 AND 999),
    midwives        integer     NOT NULL DEFAULT 0 CHECK (midwives BETWEEN 0 AND 999),
    confirmed       jsonb       NOT NULL DEFAULT '{}',
    updated_by      uuid REFERENCES users (id) ON DELETE SET NULL,
    updated_at      timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE clinic_documents (
    facility_id uuid        NOT NULL REFERENCES facilities (id) ON DELETE CASCADE,
    kind        text        NOT NULL CHECK (kind IN ('sop', 'environment', 'appointment', 'puskesmas', 'accreditation')),
    reference   text        NOT NULL,
    doc_date    date,
    until       date,
    note        text,
    file_id     uuid REFERENCES files (id) ON DELETE SET NULL,
    updated_by  uuid REFERENCES users (id) ON DELETE SET NULL,
    updated_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (facility_id, kind)
);
