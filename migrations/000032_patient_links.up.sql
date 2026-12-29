-- Links between a patient-app family member and a facility's patients row (#28). The link table is the source of truth
-- for "may this account read this patient's data": an active row joining a member the caller owns to the patient.

CREATE TABLE patient_links (
    id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    family_member_id  uuid        NOT NULL REFERENCES family_members (id) ON DELETE CASCADE,
    patient_id        uuid        NOT NULL REFERENCES patients (id) ON DELETE RESTRICT,
    facility_id       uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT, -- the patient's facility
    user_id           uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,       -- the account that owns the member
    status            text        NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'revoked')),
    created_via       text        NOT NULL CHECK (created_via IN ('check_in', 'claim')),
    consent_at        timestamptz NOT NULL,
    consent_version   text        NOT NULL,
    created_at        timestamptz NOT NULL DEFAULT now(),
    revoked_at        timestamptz,
    revoked_by        uuid        REFERENCES users (id) ON DELETE SET NULL,
    CHECK ((status = 'revoked') = (revoked_at IS NOT NULL))
);

-- One account per record, and one record per member per facility.
CREATE UNIQUE INDEX patient_links_patient_active_uidx ON patient_links (patient_id) WHERE status = 'active';
CREATE UNIQUE INDEX patient_links_member_facility_active_uidx ON patient_links (family_member_id, facility_id) WHERE status = 'active';
CREATE INDEX patient_links_member_idx ON patient_links (family_member_id) WHERE status = 'active';

-- One-time codes the clinic hands out (printed or sent) so the family can claim a record. Only the hash is stored.
CREATE TABLE patient_link_codes (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id uuid        NOT NULL REFERENCES facilities (id) ON DELETE CASCADE,
    patient_id  uuid        NOT NULL REFERENCES patients (id) ON DELETE CASCADE,
    code_hash   bytea       NOT NULL,
    expires_at  timestamptz NOT NULL,
    used_at     timestamptz,
    created_by  uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX patient_link_codes_patient_idx ON patient_link_codes (patient_id, code_hash) WHERE used_at IS NULL;

-- Claim attempts per account: the hourly/daily limits and the 24 h lockout after repeated failures count these rows.
-- Rows hold no submitted value.
CREATE TABLE patient_link_attempts (
    id      bigserial PRIMARY KEY,
    user_id uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    at      timestamptz NOT NULL DEFAULT now(),
    success boolean     NOT NULL DEFAULT false
);
CREATE INDEX patient_link_attempts_user_idx ON patient_link_attempts (user_id, at DESC);
