-- Pharmacy foundations (Phase 5 #54): the clinic's pharmacy settings and the supplier (PBF) master data. Facility scoped.
CREATE TABLE pharmacy_settings (
    facility_id         uuid        PRIMARY KEY REFERENCES facilities (id) ON DELETE CASCADE,
    pharmacy_billing    text        NOT NULL DEFAULT 'separate' CHECK (pharmacy_billing IN ('separate', 'combined')),
    pharmacist_required boolean     NOT NULL DEFAULT false,
    updated_by          uuid        REFERENCES users (id) ON DELETE SET NULL,
    updated_at          timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE suppliers (
    id              uuid         PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id     uuid         NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    name            text         NOT NULL,
    whatsapp        text,
    contact         text,
    credit_limit    bigint       NOT NULL DEFAULT 0 CHECK (credit_limit >= 0),
    verified        boolean      NOT NULL DEFAULT false,
    discount_pct    numeric(5,2) NOT NULL DEFAULT 0 CHECK (discount_pct BETWEEN 0 AND 100),
    discount_above  bigint       NOT NULL DEFAULT 0 CHECK (discount_above >= 0),
    archived_at     timestamptz,
    created_by      uuid         REFERENCES users (id) ON DELETE SET NULL,
    created_at      timestamptz  NOT NULL DEFAULT now(),
    updated_at      timestamptz  NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX suppliers_name_uidx ON suppliers (facility_id, lower(name));
CREATE INDEX suppliers_list_idx ON suppliers (facility_id, lower(name), id);
