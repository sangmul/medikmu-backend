-- In-app notifications, notification preferences and push devices.
CREATE TABLE notifications (
    id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id          uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    facility_id      uuid        REFERENCES facilities (id) ON DELETE CASCADE, -- NULL: patient-app notification
    kind             text        NOT NULL CHECK (kind IN (
        'abnormal_lab', 'appointment_request', 'message', 'security_alert', 'document', 'billing', 'system',
        'visit', 'lab', 'medicine', 'vaccine', 'chat', 'kia')),
    data             jsonb       NOT NULL DEFAULT '{}', -- IDs, counts and enums only; text is rendered at read time
    dedupe_key       text,
    family_member_id uuid        REFERENCES family_members (id) ON DELETE CASCADE,
    target_type      text        NOT NULL DEFAULT '',
    target_id        text        NOT NULL DEFAULT '',
    read_at          timestamptz,
    created_at       timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX notifications_dedupe_idx ON notifications (user_id, dedupe_key) WHERE dedupe_key IS NOT NULL;
CREATE INDEX notifications_user_idx ON notifications (user_id, created_at DESC, id DESC);
CREATE INDEX notifications_created_idx ON notifications (created_at);

-- One row per user; staff and patient preferences are separate documents (the same account can be both).
CREATE TABLE notification_preferences (
    user_id    uuid PRIMARY KEY REFERENCES users (id) ON DELETE CASCADE,
    staff      jsonb,
    patient    jsonb,
    updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE devices (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id      uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    device_id    text,
    platform     text        NOT NULL CHECK (platform IN ('web', 'android', 'ios')),
    fcm_token    text        NOT NULL,
    token_hash   text        NOT NULL UNIQUE,
    device_name  text        NOT NULL DEFAULT '',
    app_version  text        NOT NULL DEFAULT '',
    locale       text        NOT NULL DEFAULT '',
    timezone     text        NOT NULL DEFAULT '',
    created_at   timestamptz NOT NULL DEFAULT now(),
    last_seen_at timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX devices_user_device_idx ON devices (user_id, device_id) WHERE device_id IS NOT NULL;
CREATE INDEX devices_user_idx ON devices (user_id);
