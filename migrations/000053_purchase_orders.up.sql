-- Procurement (Phase 5 #57): purchase orders, their lines, the supplier's reply and the pharmacist PIN. Facility scoped.
CREATE TABLE po_counters (
    facility_id uuid   PRIMARY KEY REFERENCES facilities (id) ON DELETE CASCADE,
    last_seq    bigint NOT NULL
);

CREATE TABLE purchase_orders (
    id              uuid         PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id     uuid         NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    number          text         NOT NULL,
    supplier_id     uuid         NOT NULL REFERENCES suppliers (id) ON DELETE RESTRICT,
    status          text         NOT NULL CHECK (status IN ('awaiting', 'draft', 'sent', 'partly', 'received', 'closed')),
    kind            text         NOT NULL DEFAULT 'standard' CHECK (kind IN ('standard', 'rep', 'controlled')),
    discount        bigint       NOT NULL DEFAULT 0 CHECK (discount >= 0),
    -- the supplier's agreed discount at the time of the order (a later change to the supplier must not move it)
    discount_pct    numeric(5,2) NOT NULL DEFAULT 0,
    discount_above  bigint       NOT NULL DEFAULT 0,
    created_by      uuid         REFERENCES users (id) ON DELETE SET NULL,
    created_at      timestamptz  NOT NULL DEFAULT now(),
    sent_at         timestamptz,
    closed_at       timestamptz,
    rep_name        text,
    rep_phone       text,
    rep_taken_at    timestamptz,
    rep_delivery    text,
    rep_note        text,
    reply           jsonb,
    reply_kind      text         CHECK (reply_kind IN ('full', 'partial')),
    replied_at      timestamptz,
    CHECK ((kind = 'rep') = (rep_name IS NOT NULL)),
    CHECK ((reply IS NULL) = (reply_kind IS NULL))
);
CREATE UNIQUE INDEX purchase_orders_number_uidx ON purchase_orders (facility_id, number);
CREATE INDEX purchase_orders_list_idx ON purchase_orders (facility_id, created_at DESC, id DESC);
CREATE INDEX purchase_orders_supplier_idx ON purchase_orders (facility_id, supplier_id, status);

CREATE TABLE purchase_order_lines (
    id          uuid   PRIMARY KEY DEFAULT gen_random_uuid(),
    po_id       uuid   NOT NULL REFERENCES purchase_orders (id) ON DELETE CASCADE,
    facility_id uuid   NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    position    int    NOT NULL,
    product_id  uuid   NOT NULL REFERENCES products (id) ON DELETE RESTRICT,
    qty         int    NOT NULL CHECK (qty >= 1),
    unit_cost   bigint NOT NULL CHECK (unit_cost >= 0),
    received    int    NOT NULL DEFAULT 0 CHECK (received >= 0),
    note        text
);
CREATE UNIQUE INDEX purchase_order_lines_product_uidx ON purchase_order_lines (po_id, product_id);
CREATE INDEX purchase_order_lines_product_idx ON purchase_order_lines (facility_id, product_id);

-- The pharmacist PIN that approves rep orders: an argon2id hash per user and facility, with the lockout state.
CREATE TABLE pharmacist_pins (
    facility_id   uuid        NOT NULL REFERENCES facilities (id) ON DELETE CASCADE,
    user_id       uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    pin_hash      text        NOT NULL,
    failed_tries  int         NOT NULL DEFAULT 0,
    locked_until  timestamptz,
    updated_at    timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (facility_id, user_id)
);
