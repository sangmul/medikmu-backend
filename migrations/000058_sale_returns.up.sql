-- Returns and voids of a sale (Phase 5 #62) and the patient of a prescription sale (for the medical-read audit). Facility scoped.
ALTER TABLE sales ADD COLUMN patient_id uuid REFERENCES patients (id) ON DELETE SET NULL;

CREATE TABLE sale_returns (
    id          uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    sale_id     uuid        NOT NULL REFERENCES sales (id) ON DELETE RESTRICT,
    facility_id uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    at          timestamptz NOT NULL DEFAULT now(),
    by_user_id  uuid        REFERENCES users (id) ON DELETE SET NULL,
    reason      text        NOT NULL,
    restock     boolean     NOT NULL,
    amount      bigint      NOT NULL CHECK (amount >= 0),
    cost        bigint      NOT NULL DEFAULT 0 CHECK (cost >= 0),
    witness_user_id uuid    REFERENCES users (id) ON DELETE RESTRICT
);
CREATE INDEX sale_returns_sale_idx ON sale_returns (sale_id, at);

CREATE TABLE sale_return_items (
    id          uuid    PRIMARY KEY DEFAULT gen_random_uuid(),
    return_id   uuid    NOT NULL REFERENCES sale_returns (id) ON DELETE CASCADE,
    facility_id uuid    NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    position    integer NOT NULL,
    product_id  uuid    NOT NULL REFERENCES products (id) ON DELETE RESTRICT,
    name        text    NOT NULL,
    qty         integer NOT NULL CHECK (qty > 0),
    amount      bigint  NOT NULL CHECK (amount >= 0)
);
CREATE INDEX sale_return_items_return_idx ON sale_return_items (return_id, position);
