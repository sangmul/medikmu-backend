-- Appointment requests (Phase 2 #15). Additive. A request is a patient-app booking that needs clinic approval (a time
-- outside working hours, a new patient, or no slot chosen). Approving creates the appointments row in the same
-- transaction as the status change; the requested patient is a snapshot, the patients row is created at check-in.
CREATE TABLE appointment_requests (
    id                   uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id          uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    requested_by_user_id uuid        REFERENCES users (id) ON DELETE SET NULL,
    family_member_id     uuid        REFERENCES family_members (id) ON DELETE SET NULL,
    requested_patient    jsonb       NOT NULL,
    doctor_user_id       uuid        REFERENCES users (id) ON DELETE RESTRICT, -- null: the patient chose no doctor
    preferred_starts_at  timestamptz NOT NULL,
    visit_type           text        NOT NULL DEFAULT 'inperson' CHECK (visit_type IN ('inperson', 'video')),
    reason               text        NOT NULL DEFAULT '' CHECK (char_length(reason) <= 200),
    why_request          text        NOT NULL CHECK (why_request IN ('outside_working_hours', 'new_patient', 'no_slot_chosen')),
    contact_phone        text        NOT NULL DEFAULT '' CHECK (char_length(contact_phone) <= 30), -- PII: staff only, never logged
    status               text        NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'approved', 'declined', 'expired')),
    decline_reason       text        CHECK (decline_reason IS NULL OR char_length(decline_reason) <= 300),
    resolved_by          uuid        REFERENCES users (id) ON DELETE SET NULL, -- null when expired
    resolved_at          timestamptz,
    appointment_id       uuid        REFERENCES appointments (id) ON DELETE SET NULL,
    created_at           timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT appointment_requests_resolved_chk CHECK ((status = 'pending') = (resolved_at IS NULL))
);

CREATE INDEX appointment_requests_facility_status_idx ON appointment_requests (facility_id, status, created_at, id);
-- The expiry job scans pending rows of every facility.
CREATE INDEX appointment_requests_pending_idx ON appointment_requests (preferred_starts_at) WHERE status = 'pending';
