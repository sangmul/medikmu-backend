-- Billing (Phase 4 #39): one bill per visit, its lines and its single payment. Money is integer rupiah (bigint, never negative).
-- Facility scoped. A paid bill is immutable (enforced in the service and by the row lock in the store).
CREATE TABLE bill_counters (
    facility_id uuid   NOT NULL REFERENCES facilities (id) ON DELETE CASCADE,
    year        int    NOT NULL,
    value       bigint NOT NULL DEFAULT 0,
    PRIMARY KEY (facility_id, year)
);

CREATE TABLE bills (
    id                uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id       uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    visit_id          uuid        NOT NULL REFERENCES appointments (id) ON DELETE RESTRICT,
    number            text        NOT NULL,
    patient_id        uuid        NOT NULL REFERENCES patients (id) ON DELETE RESTRICT,
    patient_name      text        NOT NULL,   -- snapshots: a receipt must not change when the patient is edited
    patient_age_label text        NOT NULL,
    doctor_id         uuid        NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    doctor_name       text        NOT NULL,
    bill_date         date        NOT NULL,
    payer             text        NOT NULL DEFAULT 'private' CHECK (payer IN ('private', 'bpjs')), -- snapshot of the patient's payment type
    status            text        NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'paid')),
    created_by        uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at        timestamptz NOT NULL DEFAULT now(),
    paid_at           timestamptz,
    CHECK ((status = 'paid') = (paid_at IS NOT NULL))
);
CREATE UNIQUE INDEX bills_visit_uidx ON bills (facility_id, visit_id);
CREATE UNIQUE INDEX bills_number_uidx ON bills (facility_id, number);
CREATE INDEX bills_list_idx ON bills (facility_id, bill_date DESC, number DESC);
CREATE INDEX bills_doctor_idx ON bills (facility_id, doctor_id, bill_date DESC);

CREATE TABLE bill_lines (
    id            uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    bill_id       uuid        NOT NULL REFERENCES bills (id) ON DELETE CASCADE,
    facility_id   uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    kind          text        NOT NULL CHECK (kind IN ('consultation', 'lab', 'medicine', 'document', 'other')),
    label         text        NOT NULL CHECK (char_length(label) BETWEEN 1 AND 120),
    amount        bigint      NOT NULL CHECK (amount >= 0 AND amount <= 100000000),
    covered       boolean     NOT NULL DEFAULT false,
    ref           text        CHECK (ref IS NULL OR char_length(ref) <= 60),
    note          text        CHECK (note IS NULL OR char_length(note) <= 200),
    line_date     date,
    source_module text,
    source_id     text,
    created_at    timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX bill_lines_bill_idx ON bill_lines (bill_id, created_at, id);
-- A module adds the same source line once (a retry does not double-bill).
CREATE UNIQUE INDEX bill_lines_source_uidx ON bill_lines (bill_id, source_module, source_id) WHERE source_module IS NOT NULL;

CREATE TABLE bill_payments (
    id              uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    bill_id         uuid        NOT NULL UNIQUE REFERENCES bills (id) ON DELETE CASCADE,
    facility_id     uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    method          text        NOT NULL CHECK (method IN ('cash', 'qris', 'debit_card', 'bpjs')),
    due             bigint      NOT NULL CHECK (due >= 0),
    received        bigint      NOT NULL CHECK (received >= 0),
    change_amount   bigint      NOT NULL CHECK (change_amount >= 0),
    paid_by         uuid        REFERENCES users (id) ON DELETE SET NULL,
    paid_at         timestamptz NOT NULL DEFAULT now(),
    idempotency_key text
);
