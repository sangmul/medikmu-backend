-- Goods receipt, delivery problems, supplier credit notes and supplier invoices (Phase 5 #58). Facility scoped.
ALTER TABLE batches ADD COLUMN po_id uuid REFERENCES purchase_orders (id) ON DELETE SET NULL;
CREATE INDEX batches_po_idx ON batches (facility_id, po_id) WHERE po_id IS NOT NULL;

CREATE TABLE po_receipts (
    id              uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id     uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    po_id           uuid        NOT NULL REFERENCES purchase_orders (id) ON DELETE CASCADE,
    delivery_note   text,
    witness_user_id uuid        REFERENCES users (id) ON DELETE SET NULL,
    by_user_id      uuid        REFERENCES users (id) ON DELETE SET NULL,
    at              timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX po_receipts_po_idx ON po_receipts (facility_id, po_id, at DESC);

CREATE TABLE credit_counters (
    facility_id uuid   PRIMARY KEY REFERENCES facilities (id) ON DELETE CASCADE,
    last_seq    bigint NOT NULL
);

CREATE TABLE supplier_credits (
    id          uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    number      text        NOT NULL,
    supplier_id uuid        NOT NULL REFERENCES suppliers (id) ON DELETE RESTRICT,
    po_id       uuid        REFERENCES purchase_orders (id) ON DELETE SET NULL,
    product_id  uuid        REFERENCES products (id) ON DELETE SET NULL,
    qty         int,
    amount      bigint      NOT NULL CHECK (amount >= 0),
    reason      text        NOT NULL,
    status      text        NOT NULL DEFAULT 'asked' CHECK (status IN ('asked', 'received')),
    asked_at    timestamptz NOT NULL DEFAULT now(),
    received_at timestamptz,
    received_by uuid        REFERENCES users (id) ON DELETE SET NULL,
    CHECK ((status = 'received') = (received_at IS NOT NULL))
);
CREATE UNIQUE INDEX supplier_credits_number_uidx ON supplier_credits (facility_id, number);
CREATE INDEX supplier_credits_list_idx ON supplier_credits (facility_id, asked_at DESC, id DESC);

CREATE TABLE delivery_problems (
    id            uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id   uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    po_id         uuid        NOT NULL REFERENCES purchase_orders (id) ON DELETE CASCADE,
    type          text        NOT NULL CHECK (type IN ('short', 'wrong_product', 'damaged', 'short_expiry', 'wrong_price', 'cold_chain')),
    product_id    uuid        NOT NULL REFERENCES products (id) ON DELETE RESTRICT,
    batch_id      uuid        REFERENCES batches (id) ON DELETE SET NULL,
    qty           int,
    choice        text        CHECK (choice IN ('credit', 'later', 'cancel')),
    note          text,
    credit_id     uuid        REFERENCES supplier_credits (id) ON DELETE SET NULL,
    at            timestamptz NOT NULL DEFAULT now(),
    by_user_id    uuid        REFERENCES users (id) ON DELETE SET NULL
);
CREATE INDEX delivery_problems_po_idx ON delivery_problems (facility_id, po_id);

CREATE TABLE supplier_invoices (
    id          uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    supplier_id uuid        NOT NULL REFERENCES suppliers (id) ON DELETE RESTRICT,
    number      text        NOT NULL CHECK (char_length(number) BETWEEN 1 AND 60),
    po_id       uuid        REFERENCES purchase_orders (id) ON DELETE SET NULL,
    date        date        NOT NULL,
    due         date        NOT NULL,
    amount      bigint      NOT NULL CHECK (amount > 0),
    status      text        NOT NULL DEFAULT 'unpaid' CHECK (status IN ('unpaid', 'paid')),
    paid_on     date,
    paid_by     uuid        REFERENCES users (id) ON DELETE SET NULL,
    paid_method text,
    paid_ref    text,
    created_by  uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    CHECK (due >= date),
    CHECK ((status = 'paid') = (paid_on IS NOT NULL))
);
CREATE UNIQUE INDEX supplier_invoices_number_uidx ON supplier_invoices (facility_id, supplier_id, lower(number));
CREATE INDEX supplier_invoices_list_idx ON supplier_invoices (facility_id, status, due, id);
