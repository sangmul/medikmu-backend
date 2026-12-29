-- Privacy sharing and the patient's access log (#29).

-- The access log reads audit_logs by the patient's linked patient ids, newest first.
CREATE INDEX audit_logs_patient_time_idx ON audit_logs (patient_id, created_at DESC, id DESC) WHERE patient_id IS NOT NULL;

-- Which facility other than the treating one may open which part of a family member's record. The treating facility
-- (an active patient_links row) never needs a grant here.
CREATE TABLE sharing_grants (
    id                  uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    family_member_id    uuid        NOT NULL REFERENCES family_members (id) ON DELETE CASCADE,
    grantee_facility_id uuid        NOT NULL REFERENCES facilities (id) ON DELETE CASCADE,
    scope               text        NOT NULL CHECK (scope IN ('kia', 'records', 'all')),
    access              text        NOT NULL DEFAULT 'read' CHECK (access IN ('read')),
    allowed             boolean     NOT NULL DEFAULT true,
    created_at          timestamptz NOT NULL DEFAULT now(),
    updated_at          timestamptz NOT NULL DEFAULT now(),
    UNIQUE (family_member_id, grantee_facility_id, scope)
);
CREATE INDEX sharing_grants_member_idx ON sharing_grants (family_member_id);
CREATE INDEX sharing_grants_facility_idx ON sharing_grants (grantee_facility_id, family_member_id) WHERE allowed;

-- Short-lived single-use codes the patient shows ("Show my book"). Only the hash is stored.
CREATE TABLE sharing_codes (
    id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    code_hash        bytea       NOT NULL UNIQUE,
    family_member_id uuid        NOT NULL REFERENCES family_members (id) ON DELETE CASCADE,
    user_id          uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    scope            text        NOT NULL CHECK (scope IN ('kia', 'records', 'all')),
    expires_at       timestamptz NOT NULL,
    redeemed_at      timestamptz,
    redeemed_by      uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at       timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX sharing_codes_member_idx ON sharing_codes (family_member_id, scope) WHERE redeemed_at IS NULL;
