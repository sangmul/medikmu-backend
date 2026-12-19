-- Pharmacy catalogue (Phase 5 #55) and the batches that hold its stock (the stock endpoints are #56). Facility scoped.
CREATE TABLE products (
    id              uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id     uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    medicine_id     text        REFERENCES medicines (code) ON DELETE SET NULL,
    name            text        NOT NULL CHECK (char_length(name) BETWEEN 2 AND 120),
    strength        text        NOT NULL DEFAULT '' CHECK (char_length(strength) <= 80),
    grp             text        NOT NULL CHECK (char_length(grp) BETWEEN 1 AND 60),
    unit            text        NOT NULL CHECK (unit IN ('bottle', 'tablet', 'capsule', 'strip', 'sachet', 'tube', 'inhaler', 'vial', 'box', 'unit')),
    price           bigint      NOT NULL CHECK (price >= 0),
    min_stock       int         NOT NULL DEFAULT 0 CHECK (min_stock >= 0),
    rx_only         boolean     NOT NULL DEFAULT false,
    controlled      boolean     NOT NULL DEFAULT false,
    controlled_kind text        CHECK (controlled_kind IN ('narcotic', 'psychotropic')),
    emergency       boolean     NOT NULL DEFAULT false,
    supplier_id     uuid        REFERENCES suppliers (id) ON DELETE RESTRICT,
    active          boolean     NOT NULL DEFAULT true,
    created_by      uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),
    CHECK (NOT controlled OR rx_only),
    CHECK (controlled = (controlled_kind IS NOT NULL))
);
CREATE UNIQUE INDEX products_name_uidx ON products (facility_id, lower(name), lower(strength));
CREATE INDEX products_list_idx ON products (facility_id, lower(name), lower(strength), id);
CREATE INDEX products_supplier_idx ON products (facility_id, supplier_id) WHERE supplier_id IS NOT NULL;

-- A batch is kept at quantity 0 (history): movements refer to it by id. Stock never goes negative.
CREATE TABLE batches (
    id                 uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id        uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    product_id         uuid        NOT NULL REFERENCES products (id) ON DELETE RESTRICT,
    batch_no           text        NOT NULL CHECK (char_length(batch_no) BETWEEN 1 AND 60),
    expiry             date        NOT NULL,
    qty                int         NOT NULL CHECK (qty >= 0),
    received_at        date        NOT NULL DEFAULT current_date,
    unit_cost          bigint      CHECK (unit_cost >= 0),
    shelf              text        CHECK (char_length(shelf) <= 30),
    quarantine_reason  text,
    quarantined_at     timestamptz,
    quarantined_by     uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at         timestamptz NOT NULL DEFAULT now(),
    updated_at         timestamptz NOT NULL DEFAULT now(),
    CHECK ((quarantine_reason IS NULL) = (quarantined_at IS NULL))
);
CREATE UNIQUE INDEX batches_no_uidx ON batches (facility_id, product_id, lower(batch_no));
CREATE INDEX batches_fefo_idx ON batches (facility_id, product_id, expiry);
