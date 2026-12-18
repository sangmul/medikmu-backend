-- Chat between a parent (patient account) and a doctor, about one family member (#36). One conversation per (doctor profile,
-- family member). Messages are never deleted by users (archive only): chat that gives clinical advice is part of the record.
CREATE TABLE conversations (
    id                uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id       uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    doctor_profile_id uuid        NOT NULL REFERENCES doctor_profiles (id) ON DELETE RESTRICT,
    doctor_user_id    uuid        NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    family_member_id  uuid        NOT NULL REFERENCES family_members (id) ON DELETE RESTRICT,
    patient_user_id   uuid        NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    status            text        NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'archived')),
    last_message_at   timestamptz,
    created_at        timestamptz NOT NULL DEFAULT now(),
    UNIQUE (doctor_profile_id, family_member_id)
);
CREATE INDEX conversations_patient_idx ON conversations (patient_user_id, COALESCE(last_message_at, created_at) DESC);
CREATE INDEX conversations_staff_idx ON conversations (facility_id, doctor_user_id, COALESCE(last_message_at, created_at) DESC);

CREATE TABLE messages (
    id                uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    seq               bigint      GENERATED ALWAYS AS IDENTITY UNIQUE,
    conversation_id   uuid        NOT NULL REFERENCES conversations (id) ON DELETE RESTRICT,
    sender_user_id    uuid        NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    sender_role       text        NOT NULL CHECK (sender_role IN ('patient', 'doctor')),
    type              text        NOT NULL CHECK (type IN ('text', 'image', 'lab_result', 'booking', 'system')),
    body              text        NOT NULL DEFAULT '' CHECK (char_length(body) <= 4000),
    file_id           uuid,
    file_kind         text        CHECK (file_kind IN ('image', 'pdf')),
    file_content_type text,
    file_size_bytes   bigint,
    caption           text        CHECK (caption IS NULL OR char_length(caption) <= 200),
    ref_type          text        CHECK (ref_type IN ('lab_result')),
    ref_id            uuid,
    client_message_id uuid,
    created_at        timestamptz NOT NULL DEFAULT now(),
    delivered_at      timestamptz NOT NULL DEFAULT now(),
    read_at           timestamptz,
    CONSTRAINT messages_file_chk CHECK ((file_id IS NULL) = (file_kind IS NULL)),
    CONSTRAINT messages_ref_chk CHECK ((ref_type IS NULL) = (ref_id IS NULL))
);
CREATE UNIQUE INDEX messages_client_uidx ON messages (conversation_id, client_message_id) WHERE client_message_id IS NOT NULL;
CREATE INDEX messages_conversation_idx ON messages (conversation_id, seq);
CREATE INDEX messages_unread_idx ON messages (conversation_id, sender_role) WHERE read_at IS NULL;
