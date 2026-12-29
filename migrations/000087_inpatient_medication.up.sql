-- Inpatient medication orders and the administration record (Phase 5 #66). Facility scoped; every table holds medical data.
-- Names of staff and the medicine are copied as text so the record still reads the same after a staff member or a product changes.
CREATE TABLE medication_orders (
    id                uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id       uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    admission_id      uuid        NOT NULL REFERENCES admissions (id) ON DELETE CASCADE,
    product_id        uuid        NOT NULL REFERENCES products (id) ON DELETE RESTRICT,
    name              text        NOT NULL,
    strength          text        NOT NULL DEFAULT '',
    unit              text        NOT NULL,
    route             text        NOT NULL CHECK (route IN ('by_mouth', 'iv', 'under_the_skin', 'nebulizer', 'inhaled', 'other')),
    freq              text        NOT NULL CHECK (freq IN ('qd', 'bid', 'tid', 'qid', 'night', 'prn')),
    qty_per_dose      int         NOT NULL CHECK (qty_per_dose BETWEEN 1 AND 20),
    note              text,
    start_date        date        NOT NULL,
    days              int         CHECK (days BETWEEN 1 AND 30),
    needs_second_check boolean    NOT NULL DEFAULT false,
    ordered_by        uuid        REFERENCES users (id) ON DELETE SET NULL,
    ordered_by_name   text        NOT NULL,
    ordered_at        timestamptz NOT NULL DEFAULT now(),
    stopped_at        timestamptz,
    stopped_by        uuid        REFERENCES users (id) ON DELETE SET NULL,
    stopped_by_name   text,
    stop_reason       text,
    held_at           timestamptz,
    held_by           uuid        REFERENCES users (id) ON DELETE SET NULL,
    held_by_name      text,
    hold_reason       text,
    CHECK ((stopped_at IS NULL) = (stopped_by_name IS NULL) AND (stopped_at IS NULL) = (stop_reason IS NULL)),
    CHECK ((held_at IS NULL) = (held_by_name IS NULL) AND (held_at IS NULL) = (hold_reason IS NULL))
);
-- One live order per medicine and stay, enforced by the database.
CREATE UNIQUE INDEX medication_orders_live ON medication_orders (admission_id, product_id) WHERE stopped_at IS NULL;
CREATE INDEX medication_orders_admission ON medication_orders (facility_id, admission_id, ordered_at, id);

CREATE TABLE doses (
    id              uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id     uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    admission_id    uuid        NOT NULL REFERENCES admissions (id) ON DELETE CASCADE,
    order_id        uuid        NOT NULL REFERENCES medication_orders (id) ON DELETE CASCADE,
    slot            timestamptz NOT NULL,
    status          text        NOT NULL CHECK (status IN ('given', 'held')),
    at              timestamptz NOT NULL DEFAULT now(),
    by_user         uuid        REFERENCES users (id) ON DELETE SET NULL,
    by_name         text        NOT NULL,
    checker_user_id uuid        REFERENCES users (id) ON DELETE SET NULL,
    checker_name    text,
    note            text,
    qty             int         NOT NULL DEFAULT 0 CHECK (qty >= 0),
    bill_line_id    uuid,
    UNIQUE (order_id, slot),
    CHECK (status = 'given' OR qty = 0)
);
CREATE INDEX doses_admission ON doses (facility_id, admission_id, slot);
CREATE INDEX doses_facility_slot ON doses (facility_id, slot);

CREATE TABLE dose_allocations (
    id          uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    dose_id     uuid        NOT NULL REFERENCES doses (id) ON DELETE CASCADE,
    batch_id    uuid        NOT NULL REFERENCES batches (id) ON DELETE RESTRICT,
    batch_no    text        NOT NULL,
    expiry      date        NOT NULL,
    qty         int         NOT NULL CHECK (qty > 0),
    unit_cost   bigint      CHECK (unit_cost >= 0)
);
CREATE INDEX dose_allocations_dose ON dose_allocations (dose_id);
