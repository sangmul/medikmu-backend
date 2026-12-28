-- SATUSEHAT needs the doctor of a visit as a Practitioner (found by the doctor's NIK) and a Location of the facility on every Encounter.
-- The doctor's NIK is stored sealed (AES-GCM, key SATUSEHAT_ENC_KEY); the IHS number found from it is a cache.
CREATE TABLE satusehat_practitioners (
    facility_id uuid        NOT NULL REFERENCES facilities (id) ON DELETE CASCADE,
    user_id     uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    nik_enc     bytea       NOT NULL,
    ihs_number  text,
    updated_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (facility_id, user_id)
);

-- The id SATUSEHAT gave the facility's Location, created once on the first send.
ALTER TABLE satusehat_connections ADD COLUMN location_id text;
