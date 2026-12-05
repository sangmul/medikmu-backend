-- Facility profile extras, pharmacy kind, documents, settings and practitioner credentials. Additive.
ALTER TABLE facilities DROP CONSTRAINT facilities_kind_check;
ALTER TABLE facilities ADD CONSTRAINT facilities_kind_check CHECK (kind IN ('solo_doctor', 'clinic', 'hospital', 'pharmacy'));

ALTER TABLE facilities
    ADD COLUMN clinic_class             text CHECK (clinic_class IN ('bersama', 'pratama', 'utama')),
    ADD COLUMN email                    text        NOT NULL DEFAULT '',
    ADD COLUMN city                     text        NOT NULL DEFAULT '',
    ADD COLUMN postal_code              text        NOT NULL DEFAULT '',
    ADD COLUMN operating_permit_number  text        NOT NULL DEFAULT '',
    ADD COLUMN pic_name                 text        NOT NULL DEFAULT '',
    ADD COLUMN pic_sip_number           text        NOT NULL DEFAULT '',
    ADD COLUMN facility_code            text        NOT NULL DEFAULT '',
    ADD COLUMN hospital_class           text CHECK (hospital_class IN ('A', 'B', 'C', 'D')),
    ADD COLUMN beds                     int CHECK (beds >= 0),
    ADD COLUMN admin_contact_name       text        NOT NULL DEFAULT '',
    ADD COLUMN admin_contact_email      text        NOT NULL DEFAULT '',
    ADD COLUMN sia_number               text        NOT NULL DEFAULT '',
    ADD COLUMN apj_name                 text        NOT NULL DEFAULT '',
    ADD COLUMN logo_file_id             uuid REFERENCES files (id) ON DELETE SET NULL,
    ADD COLUMN verification_status      text        NOT NULL DEFAULT 'pending' CHECK (verification_status IN ('pending', 'verified', 'rejected')),
    ADD COLUMN services                 text[]      NOT NULL DEFAULT '{}',
    ADD COLUMN specialties              text[]      NOT NULL DEFAULT '{}',
    ADD COLUMN departments              text[]      NOT NULL DEFAULT '{}';

CREATE TABLE facility_documents (
    facility_id uuid        NOT NULL REFERENCES facilities (id) ON DELETE CASCADE,
    kind        text        NOT NULL CHECK (kind IN ('operating_permit', 'sia', 'str', 'sip', 'stra', 'sipa', 'other')),
    file_id     uuid        NOT NULL REFERENCES files (id) ON DELETE CASCADE,
    created_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (facility_id, file_id)
);

-- Created lazily with defaults on first write.
CREATE TABLE facility_settings (
    facility_id         uuid PRIMARY KEY REFERENCES facilities (id) ON DELETE CASCADE,
    pharmacy_billing    text        NOT NULL DEFAULT 'separate' CHECK (pharmacy_billing IN ('separate', 'combined')),
    pharmacist_required boolean     NOT NULL DEFAULT false,
    accepted_payments   jsonb       NOT NULL DEFAULT '{"cash": true, "qris": true, "card": true, "bpjs": true, "insurance": false}',
    updated_by          uuid        REFERENCES users (id) ON DELETE SET NULL,
    updated_at          timestamptz NOT NULL DEFAULT now()
);

-- A person's professional registrations, written at invite acceptance and by the practitioner settings.
CREATE TABLE practitioner_credentials (
    user_id     uuid PRIMARY KEY REFERENCES users (id) ON DELETE CASCADE,
    str_number  text        NOT NULL DEFAULT '',
    str_expiry  date,
    sip_number  text        NOT NULL DEFAULT '',
    sip_expiry  date,
    stra_number text        NOT NULL DEFAULT '',
    sipa_number text        NOT NULL DEFAULT '',
    sipa_expiry date,
    updated_at  timestamptz NOT NULL DEFAULT now()
);
