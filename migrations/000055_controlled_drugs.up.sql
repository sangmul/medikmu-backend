-- Controlled drugs (Phase 5 #59): daily counts with a witness and signed order forms. Facility scoped.
CREATE TABLE controlled_counts (
    id              uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id     uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    at              timestamptz NOT NULL DEFAULT now(),
    by_user_id      uuid        NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    witness_user_id uuid        NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    CHECK (by_user_id <> witness_user_id)
);
CREATE INDEX controlled_counts_list_idx ON controlled_counts (facility_id, at DESC, id DESC);

CREATE TABLE controlled_count_lines (
    count_id    uuid NOT NULL REFERENCES controlled_counts (id) ON DELETE CASCADE,
    facility_id uuid NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    product_id  uuid NOT NULL REFERENCES products (id) ON DELETE RESTRICT,
    expected    int  NOT NULL CHECK (expected >= 0),
    counted     int  NOT NULL CHECK (counted >= 0),
    reason      text,
    PRIMARY KEY (count_id, product_id)
);
CREATE INDEX controlled_count_lines_product_idx ON controlled_count_lines (facility_id, product_id);

CREATE TABLE form_counters (
    facility_id uuid   NOT NULL REFERENCES facilities (id) ON DELETE CASCADE,
    kind        text   NOT NULL CHECK (kind IN ('narcotic', 'psychotropic')),
    year        int    NOT NULL,
    last_seq    bigint NOT NULL,
    PRIMARY KEY (facility_id, kind, year)
);

CREATE TABLE order_forms (
    id          uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    po_id       uuid        NOT NULL REFERENCES purchase_orders (id) ON DELETE CASCADE,
    kind        text        NOT NULL CHECK (kind IN ('narcotic', 'psychotropic')),
    number      text        NOT NULL,
    copies      int         NOT NULL CHECK (copies >= 1),
    signed_at   timestamptz,
    signed_by   uuid        REFERENCES users (id) ON DELETE SET NULL,
    sipa        text,
    CHECK ((signed_at IS NULL) = (sipa IS NULL))
);
CREATE UNIQUE INDEX order_forms_number_uidx ON order_forms (facility_id, number);
CREATE INDEX order_forms_po_idx ON order_forms (facility_id, po_id);

CREATE TABLE order_form_products (
    form_id    uuid NOT NULL REFERENCES order_forms (id) ON DELETE CASCADE,
    product_id uuid NOT NULL REFERENCES products (id) ON DELETE RESTRICT,
    PRIMARY KEY (form_id, product_id)
);
