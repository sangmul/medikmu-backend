-- Pharmacy sales (Phase 5 #61): one per prescription hand-over with something to pay or claim, and, later, the counter sales
-- (#62). Facility scoped. Money is integer rupiah.
CREATE TABLE sale_counters (
    facility_id uuid    NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    year        integer NOT NULL,
    last        integer NOT NULL DEFAULT 0,
    PRIMARY KEY (facility_id, year)
);

CREATE TABLE sales (
    id                 uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id        uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    number             text        NOT NULL,
    source             text        NOT NULL CHECK (source IN ('counter', 'prescription')),
    prescription_id    uuid        REFERENCES prescriptions (id) ON DELETE RESTRICT,
    rx_number          text,
    at                 timestamptz NOT NULL DEFAULT now(),
    customer           text        NOT NULL DEFAULT '',
    method             text        NOT NULL CHECK (method IN ('cash', 'qris', 'debit', 'bpjs', 'visit_bill')),
    value              bigint      NOT NULL CHECK (value >= 0),
    total              bigint      NOT NULL CHECK (total >= 0),
    paid               bigint      NOT NULL CHECK (paid >= 0),
    change             bigint      NOT NULL DEFAULT 0 CHECK (change >= 0),
    bpjs_covered       boolean     NOT NULL DEFAULT false,
    billing_note       text,
    cost               bigint      NOT NULL DEFAULT 0,
    cost_known         boolean     NOT NULL DEFAULT true,
    visit_bill_line_id uuid,
    served_by          uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at         timestamptz NOT NULL DEFAULT now(),
    UNIQUE (facility_id, number)
);
-- One sale per prescription: a retry of the hand-over can never charge twice.
CREATE UNIQUE INDEX sales_prescription_uniq ON sales (facility_id, prescription_id) WHERE prescription_id IS NOT NULL;
CREATE INDEX sales_at_idx ON sales (facility_id, at DESC, id);

CREATE TABLE sale_items (
    id          uuid    PRIMARY KEY DEFAULT gen_random_uuid(),
    sale_id     uuid    NOT NULL REFERENCES sales (id) ON DELETE CASCADE,
    facility_id uuid    NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    position    integer NOT NULL,
    product_id  uuid    NOT NULL REFERENCES products (id) ON DELETE RESTRICT,
    name        text    NOT NULL,
    strength    text    NOT NULL DEFAULT '',
    unit        text    NOT NULL DEFAULT '',
    qty         integer NOT NULL CHECK (qty > 0),
    unit_price  bigint  NOT NULL CHECK (unit_price >= 0)
);
CREATE INDEX sale_items_sale_idx ON sale_items (sale_id, position);

CREATE TABLE sale_fees (
    id          uuid    PRIMARY KEY DEFAULT gen_random_uuid(),
    sale_id     uuid    NOT NULL REFERENCES sales (id) ON DELETE CASCADE,
    facility_id uuid    NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    position    integer NOT NULL,
    label       text    NOT NULL,
    amount      bigint  NOT NULL CHECK (amount > 0)
);
CREATE INDEX sale_fees_sale_idx ON sale_fees (sale_id, position);

CREATE TABLE sale_allocations (
    id          uuid    PRIMARY KEY DEFAULT gen_random_uuid(),
    sale_id     uuid    NOT NULL REFERENCES sales (id) ON DELETE CASCADE,
    facility_id uuid    NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    position    integer NOT NULL,
    product_id  uuid    NOT NULL REFERENCES products (id) ON DELETE RESTRICT,
    batch_id    uuid    NOT NULL REFERENCES batches (id) ON DELETE RESTRICT,
    batch_no    text    NOT NULL,
    expiry      date    NOT NULL,
    qty         integer NOT NULL CHECK (qty > 0),
    unit_cost   bigint,
    returned    integer NOT NULL DEFAULT 0 CHECK (returned >= 0 AND returned <= qty)
);
CREATE INDEX sale_allocations_sale_idx ON sale_allocations (sale_id, position);
