-- SATUSEHAT identity verification (KYC): each time staff start one for a patient, the code the platform issued is kept
-- (the platform's documentation asks for it), sealed with SATUSEHAT_ENC_KEY, until it expires.
CREATE TABLE satusehat_kyc_sessions (
    id            uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id   uuid        NOT NULL REFERENCES facilities (id) ON DELETE CASCADE,
    patient_id    uuid        NOT NULL REFERENCES patients (id) ON DELETE CASCADE,
    requested_by  uuid        NOT NULL REFERENCES users (id),
    ihs_number    text        NOT NULL,
    challenge_enc bytea       NOT NULL,
    expires_at    timestamptz NOT NULL,
    created_at    timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX satusehat_kyc_sessions_patient_idx ON satusehat_kyc_sessions (facility_id, patient_id, created_at DESC);
