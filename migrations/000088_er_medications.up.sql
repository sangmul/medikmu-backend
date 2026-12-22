-- ER medication from clinic stock (Phase 5 #71): what was given to an ER case, the batches it came from and who witnessed a controlled drug.
-- The stock itself (batches, stock_movements) belongs to the pharmacy module; the case's bill belongs to billing (bills.visit_ref_type = 'er_case').

CREATE TABLE er_medications (
    id              uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id     uuid        NOT NULL REFERENCES facilities (id),
    case_id         uuid        NOT NULL REFERENCES er_cases (id),
    product_id      uuid        NOT NULL REFERENCES products (id),
    name            text        NOT NULL,
    strength        text        NOT NULL DEFAULT '',
    unit            text        NOT NULL DEFAULT '',
    qty             int         NOT NULL CHECK (qty BETWEEN 1 AND 999),
    unit_price      bigint      NOT NULL CHECK (unit_price >= 0),
    at              timestamptz NOT NULL,
    by_user_id      uuid        NOT NULL REFERENCES users (id),
    by_name         text        NOT NULL,
    witness_user_id uuid        REFERENCES users (id),
    witness_name    text,
    note            text        NOT NULL DEFAULT '',
    bill_line_id    uuid,
    voided_at       timestamptz,
    voided_by_name  text,
    void_reason     text,
    CHECK ((voided_at IS NULL) = (void_reason IS NULL))
);

CREATE INDEX er_medications_case_idx ON er_medications (case_id, at);

CREATE TABLE er_medication_allocations (
    medication_id uuid   NOT NULL REFERENCES er_medications (id),
    facility_id   uuid   NOT NULL REFERENCES facilities (id),
    batch_id      uuid   NOT NULL REFERENCES batches (id),
    batch_no      text   NOT NULL,
    expiry        date   NOT NULL,
    qty           int    NOT NULL CHECK (qty >= 1),
    unit_cost     bigint CHECK (unit_cost >= 0),
    PRIMARY KEY (medication_id, batch_id)
);
