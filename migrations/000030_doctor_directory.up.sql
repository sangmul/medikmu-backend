-- Public doctor directory for the patient app (Phase 2 #26). Additive.

-- The opaque public doctor id (one per facility profile) and the extra profile fields the directory shows.
ALTER TABLE doctor_profiles
    ADD COLUMN id               uuid     NOT NULL DEFAULT gen_random_uuid(),
    ADD COLUMN years_experience smallint CHECK (years_experience BETWEEN 0 AND 80),
    ADD COLUMN languages        text[]   NOT NULL DEFAULT '{id}';
CREATE UNIQUE INDEX doctor_profiles_id_uidx ON doctor_profiles (id);
CREATE INDEX doctor_profiles_public_idx ON doctor_profiles (specialty) WHERE listed_publicly AND bookable;

-- Reviews of a doctor. Reading is built (#26); writing them after a completed booking is post-MVP, so booking_id has no
-- foreign key yet (bookings arrive with #27). The author is a first name or relation label, never a full patient name.
CREATE TABLE doctor_reviews (
    id                uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    doctor_profile_id uuid        NOT NULL REFERENCES doctor_profiles (id) ON DELETE CASCADE,
    booking_id        uuid        UNIQUE,
    rating            smallint    NOT NULL CHECK (rating BETWEEN 1 AND 5),
    text              text        NOT NULL DEFAULT '' CHECK (char_length(text) <= 1000),
    author_label      text        NOT NULL CHECK (char_length(author_label) BETWEEN 1 AND 80),
    created_at        timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX doctor_reviews_doctor_idx ON doctor_reviews (doctor_profile_id, created_at DESC, id DESC);
