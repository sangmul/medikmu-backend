-- The safety check snapshot stored when a pharmacist verifies a prescription (Phase 5 #60). Facility scoped (the pharmacy's).
CREATE TABLE rx_verification_checks (
    id              uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id     uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    prescription_id uuid        NOT NULL REFERENCES prescriptions (id) ON DELETE RESTRICT,
    checks          jsonb       NOT NULL,
    forced_reason   text,
    at              timestamptz NOT NULL DEFAULT now(),
    by_user_id      uuid        REFERENCES users (id) ON DELETE SET NULL
);
CREATE INDEX rx_verification_checks_rx_idx ON rx_verification_checks (facility_id, prescription_id, at DESC);
