-- Doctors directory and profile (Phase 2 #11). Additive.

-- Per-facility IANA timezone; schedules and slots (issue #12) are interpreted in it.
ALTER TABLE facilities ADD COLUMN timezone text NOT NULL DEFAULT 'Asia/Jakarta';

-- Per-facility doctor profile. A doctor in two facilities has one row per facility.
-- There is no FK to memberships (its unique key is (user_id, facility_id, role)); queries join memberships
-- instead, so a removed member's profile is hidden but kept.
CREATE TABLE doctor_profiles (
    facility_id       uuid        NOT NULL REFERENCES facilities (id) ON DELETE CASCADE,
    user_id           uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    specialty         text        NOT NULL DEFAULT 'general_practice' CHECK (specialty IN (
        'pediatrics', 'general_practice', 'internal_medicine', 'cardiology', 'obgyn', 'dentistry',
        'dermatology', 'ophthalmology', 'psychiatry', 'ent', 'neurology', 'orthopedics')),
    title             text        NOT NULL DEFAULT '',
    bio               text        NOT NULL DEFAULT '' CHECK (char_length(bio) <= 1000),
    phone             text        NOT NULL DEFAULT '',
    str_number        text        NOT NULL DEFAULT '',
    str_expiry        date,
    sip_number        text        NOT NULL DEFAULT '',
    sip_expiry        date,
    slot_minutes      smallint    NOT NULL DEFAULT 30 CHECK (slot_minutes IN (10, 15, 20, 30, 45, 60)),
    fee_in_person_idr bigint      NOT NULL DEFAULT 0 CHECK (fee_in_person_idr >= 0),
    fee_video_idr     bigint      NOT NULL DEFAULT 0 CHECK (fee_video_idr >= 0),
    bookable          boolean     NOT NULL DEFAULT false,
    listed_publicly   boolean     NOT NULL DEFAULT false,
    created_at        timestamptz NOT NULL DEFAULT now(),
    updated_at        timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (facility_id, user_id)
);
