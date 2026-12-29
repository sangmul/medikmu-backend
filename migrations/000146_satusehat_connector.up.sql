-- SATUSEHAT connector: one connection per facility (its own organisation and OAuth2 client), a cache of patients' IHS numbers and an
-- outbox of finished visits to send. The client secret is stored sealed (AES-GCM, key from SATUSEHAT_ENC_KEY), never in plain text.
CREATE TABLE satusehat_connections (
    facility_id       uuid PRIMARY KEY REFERENCES facilities (id) ON DELETE CASCADE,
    organization_id   text        NOT NULL,
    client_id         text        NOT NULL,
    client_secret_enc bytea       NOT NULL,
    enabled           boolean     NOT NULL DEFAULT false,
    -- Only visits finished after this moment are sent: turning the connector on never back-fills old records.
    enabled_since     timestamptz,
    last_check_at     timestamptz,
    last_check_ok     boolean,
    updated_by        uuid,
    updated_at        timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE satusehat_patients (
    facility_id uuid        NOT NULL REFERENCES facilities (id) ON DELETE CASCADE,
    patient_id  uuid        NOT NULL REFERENCES patients (id) ON DELETE CASCADE,
    ihs_number  text        NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (facility_id, patient_id)
);

CREATE TABLE satusehat_outbox (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id     uuid        NOT NULL REFERENCES facilities (id) ON DELETE CASCADE,
    appointment_id  uuid        NOT NULL REFERENCES appointments (id) ON DELETE CASCADE,
    status          text        NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'sent', 'failed')),
    attempts        integer     NOT NULL DEFAULT 0,
    next_attempt_at timestamptz NOT NULL DEFAULT now(),
    -- A short error code (auth_failed, patient_not_found, rejected, unavailable), never the remote message.
    last_error      text,
    encounter_ihs   text,
    sent_at         timestamptz,
    created_at      timestamptz NOT NULL DEFAULT now(),
    UNIQUE (facility_id, appointment_id)
);
CREATE INDEX satusehat_outbox_due ON satusehat_outbox (next_attempt_at) WHERE status = 'pending';
