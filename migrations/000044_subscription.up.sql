-- Medikmu's own licence billing (Phase 4 #41): the facility's trial, one-time licence, yearly support and the invoices paid
-- through a payment gateway. Not the clinic's patient billing. Money is integer rupiah. Facility scoped.
CREATE TABLE subscriptions (
    facility_id      uuid   PRIMARY KEY REFERENCES facilities (id) ON DELETE CASCADE,
    trial_started_on date   NOT NULL,
    licence_kind     text   NOT NULL CHECK (licence_kind IN ('doctor', 'bersama', 'pratama', 'utama', 'pharmacy', 'hospital')),
    licence_paid_on  date,
    support_id       text   CHECK (support_id IN ('priority', 'pro')),
    support_until    date,
    invoice_seq      bigint NOT NULL DEFAULT 0
);

CREATE TABLE invoices (
    id          uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id uuid        NOT NULL REFERENCES facilities (id) ON DELETE CASCADE,
    number      text        NOT NULL,
    kind        text        NOT NULL CHECK (kind IN ('licence', 'support')),
    support_id  text        CHECK (support_id IN ('priority', 'pro')),
    item        text        NOT NULL,
    amount      bigint      NOT NULL CHECK (amount > 0),
    status      text        NOT NULL DEFAULT 'unpaid' CHECK (status IN ('unpaid', 'paid')),
    issued_on   date        NOT NULL,
    paid_on     date,
    created_at  timestamptz NOT NULL DEFAULT now(),
    CHECK ((status = 'paid') = (paid_on IS NOT NULL))
);
CREATE UNIQUE INDEX invoices_number_uidx ON invoices (facility_id, number);
CREATE UNIQUE INDEX invoices_one_licence_uidx ON invoices (facility_id) WHERE kind = 'licence';
CREATE UNIQUE INDEX invoices_one_open_support_uidx ON invoices (facility_id) WHERE kind = 'support' AND status = 'unpaid';
CREATE INDEX invoices_list_idx ON invoices (facility_id, issued_on DESC, number DESC);

CREATE TABLE invoice_payments (
    id           uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    invoice_id   uuid        NOT NULL REFERENCES invoices (id) ON DELETE CASCADE,
    facility_id  uuid        NOT NULL REFERENCES facilities (id) ON DELETE CASCADE,
    provider     text        NOT NULL,
    provider_ref text        NOT NULL DEFAULT '',
    method       text        NOT NULL CHECK (method IN ('bca_va', 'qris')),
    amount       bigint      NOT NULL CHECK (amount > 0),
    status       text        NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'paid', 'expired', 'failed')),
    flag         text        CHECK (flag IN ('amount_mismatch', 'duplicate_settlement')),
    va_number    text,
    qr_string    text,
    expires_at   timestamptz NOT NULL,
    settled_at   timestamptz,
    raw_webhook  jsonb,       -- the provider's last callback without its signature; never card data
    created_at   timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX invoice_payments_invoice_idx ON invoice_payments (invoice_id, created_at DESC);
