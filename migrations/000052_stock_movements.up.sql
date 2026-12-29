-- Stock movements (Phase 5 #56): the append-only history of every stock change. Written in the same transaction as the change.
CREATE TABLE stock_movements (
    id              uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id     uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    product_id      uuid        NOT NULL REFERENCES products (id) ON DELETE RESTRICT,
    batch_id        uuid        NOT NULL REFERENCES batches (id) ON DELETE RESTRICT,
    batch_no        text        NOT NULL,
    type            text        NOT NULL CHECK (type IN ('receive', 'dispense', 'sale', 'return', 'writeoff', 'adjust')),
    qty             int         NOT NULL,  -- signed: plus in, minus out; 0 for a hold or release
    reason          text,
    ref             text,
    unit_cost       bigint      CHECK (unit_cost >= 0),
    witness_user_id uuid        REFERENCES users (id) ON DELETE RESTRICT,
    by_user_id      uuid        REFERENCES users (id) ON DELETE RESTRICT,
    at              timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX stock_movements_list_idx ON stock_movements (facility_id, at DESC, id DESC);
CREATE INDEX stock_movements_product_idx ON stock_movements (facility_id, product_id, at DESC);
CREATE INDEX stock_movements_ref_idx ON stock_movements (facility_id, ref) WHERE ref IS NOT NULL;

-- Append-only: no UPDATE and no DELETE, whoever the database user is.
CREATE FUNCTION stock_movements_append_only() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'stock_movements is append-only' USING ERRCODE = 'check_violation';
END $$;
CREATE TRIGGER stock_movements_append_only BEFORE UPDATE OR DELETE ON stock_movements FOR EACH ROW EXECUTE FUNCTION stock_movements_append_only();
CREATE TRIGGER stock_movements_no_truncate BEFORE TRUNCATE ON stock_movements FOR EACH STATEMENT EXECUTE FUNCTION stock_movements_append_only();
