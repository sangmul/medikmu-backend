-- File metadata. Bytes live in object storage; the key is random and never contains names.
CREATE TABLE files (
    id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    owner_user_id    uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    facility_id      uuid        REFERENCES facilities (id) ON DELETE SET NULL,
    purpose          text        NOT NULL CHECK (purpose IN (
        'permit_document', 'facility_logo', 'practitioner_photo', 'lab_result', 'sketch', 'report_pdf',
        'avatar', 'chat_attachment', 'medical_document', 'lab_report')),
    storage_key      text        NOT NULL UNIQUE,
    file_name        text        NOT NULL,
    content_type     text        NOT NULL,
    size_bytes       bigint      NOT NULL CHECK (size_bytes > 0),
    sha256           text        NOT NULL,
    status           text        NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'ready', 'quarantined', 'deleted')),
    attached_to_type text,
    attached_to_id   text,
    created_at       timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX files_owner_idx ON files (owner_user_id, created_at DESC);
CREATE INDEX files_facility_idx ON files (facility_id) WHERE facility_id IS NOT NULL;
CREATE INDEX files_sweep_idx ON files (status, created_at) WHERE status IN ('pending', 'ready');
