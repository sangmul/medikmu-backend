-- Labs (Phase 2 #20): the global test catalog, facility overrides, outside-lab suggestions, lab orders and one result row
-- per ordered test (result columns arrive with #21). Additive.

-- GLOBAL reference tables (no facility_id): read-only for tenants.
CREATE TABLE lab_tests (
    code               text    PRIMARY KEY CHECK (code ~ '^[A-Z0-9_]{1,40}$'),
    name               text    NOT NULL CHECK (char_length(name) BETWEEN 1 AND 120),
    label              text    CHECK (label IS NULL OR char_length(label) BETWEEN 1 AND 160),
    sample             text    NOT NULL CHECK (sample IN ('blood', 'urine', 'stool', 'other')),
    tube               text    NOT NULL DEFAULT '' CHECK (char_length(tube) <= 80),
    tat_minutes        integer NOT NULL CHECK (tat_minutes > 0),
    fasting_required   boolean NOT NULL DEFAULT false,
    bpjs_covered       boolean NOT NULL DEFAULT false,
    standard_price_idr bigint  NOT NULL CHECK (standard_price_idr >= 0),
    active             boolean NOT NULL DEFAULT true,
    sort_order         integer NOT NULL DEFAULT 0
);

CREATE TABLE lab_analytes (
    test_code  text    NOT NULL REFERENCES lab_tests (code) ON DELETE CASCADE,
    code       text    NOT NULL CHECK (code ~ '^[A-Z0-9_]{1,40}$'),
    name       text    NOT NULL CHECK (char_length(name) BETWEEN 1 AND 120),
    unit       text    NOT NULL DEFAULT '' CHECK (char_length(unit) <= 30),
    ref_low    numeric NOT NULL,
    ref_high   numeric NOT NULL,
    sort_order integer NOT NULL DEFAULT 0,
    PRIMARY KEY (test_code, code),
    CHECK (ref_low <= ref_high)
);

-- Tenant overrides of the catalog: a clinic may switch a test off or charge its own price.
CREATE TABLE facility_lab_tests (
    facility_id uuid    NOT NULL REFERENCES facilities (id) ON DELETE CASCADE,
    test_code   text    NOT NULL REFERENCES lab_tests (code) ON DELETE CASCADE,
    enabled     boolean NOT NULL DEFAULT true,
    price_idr   bigint  CHECK (price_idr IS NULL OR price_idr >= 0),
    PRIMARY KEY (facility_id, test_code)
);

-- Outside labs a facility added (the global suggestions are fixed in code).
CREATE TABLE lab_destinations (
    id          uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id uuid        NOT NULL REFERENCES facilities (id) ON DELETE CASCADE,
    name        text        NOT NULL CHECK (char_length(name) BETWEEN 1 AND 80),
    created_by  uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX lab_destinations_name_uidx ON lab_destinations (facility_id, lower(name));

-- Per facility, per kind and year counter of order numbers and accession numbers. Incrementing it inside the order
-- transaction serializes concurrent orders of one facility, so numbers are gapless and unique.
CREATE TABLE lab_counters (
    facility_id uuid     NOT NULL REFERENCES facilities (id) ON DELETE CASCADE,
    kind        text     NOT NULL CHECK (kind IN ('order', 'accession')),
    year        smallint NOT NULL,
    last_value  integer  NOT NULL,
    PRIMARY KEY (facility_id, kind, year)
);

CREATE TABLE lab_orders (
    id                uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id       uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    order_number      text        NOT NULL,
    patient_id        uuid        NOT NULL REFERENCES patients (id) ON DELETE RESTRICT,
    appointment_id    uuid        REFERENCES appointments (id) ON DELETE RESTRICT,
    ordered_by        uuid        NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    priority          text        NOT NULL CHECK (priority IN ('routine', 'urgent')),
    destination       text        NOT NULL CHECK (destination IN ('internal', 'external')),
    external_lab_name text        CHECK (external_lab_name IS NULL OR char_length(external_lab_name) BETWEEN 1 AND 80),
    wait_for_visit    boolean     NOT NULL DEFAULT false,
    reason            text        NOT NULL DEFAULT '' CHECK (char_length(reason) <= 500),
    status            text        NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'completed', 'cancelled')),
    cancelled_by      uuid        REFERENCES users (id) ON DELETE RESTRICT,
    cancelled_at      timestamptz,
    ordered_at        timestamptz NOT NULL,
    CONSTRAINT lab_orders_external_chk CHECK ((destination = 'external') = (external_lab_name IS NOT NULL)),
    CONSTRAINT lab_orders_wait_chk CHECK (NOT wait_for_visit OR destination = 'internal'),
    CONSTRAINT lab_orders_cancel_chk CHECK ((status = 'cancelled') = (cancelled_at IS NOT NULL))
);
CREATE UNIQUE INDEX lab_orders_number_uidx ON lab_orders (facility_id, order_number);
CREATE INDEX lab_orders_patient_idx ON lab_orders (facility_id, patient_id, ordered_at DESC, id DESC);
CREATE INDEX lab_orders_status_idx ON lab_orders (facility_id, status);
CREATE INDEX lab_orders_visit_idx ON lab_orders (facility_id, appointment_id) WHERE appointment_id IS NOT NULL;

CREATE TABLE lab_results (
    id           uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id  uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    order_id     uuid        NOT NULL REFERENCES lab_orders (id) ON DELETE RESTRICT,
    patient_id   uuid        NOT NULL REFERENCES patients (id) ON DELETE RESTRICT,
    test_code    text        NOT NULL REFERENCES lab_tests (code) ON DELETE RESTRICT,
    accession    text        NOT NULL,
    status       text        NOT NULL CHECK (status IN ('waiting_for_sample', 'sent_external', 'resulted', 'cancelled')),
    bpjs_covered boolean     NOT NULL DEFAULT false,
    created_at   timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX lab_results_accession_uidx ON lab_results (facility_id, accession);
CREATE UNIQUE INDEX lab_results_order_test_uidx ON lab_results (order_id, test_code);
CREATE INDEX lab_results_patient_idx ON lab_results (facility_id, patient_id, created_at DESC);

-- Seed: the eight tests of the web catalog (features/labs/data/labs.seed.ts). Prices are the standard price in rupiah.
INSERT INTO lab_tests (code, name, label, sample, tube, tat_minutes, fasting_required, bpjs_covered, standard_price_idr, sort_order) VALUES
    ('CBC',            'Complete blood count', NULL,                          'blood', 'Purple tube (EDTA)',   120,  false, true,  75000,  10),
    ('CRP',            'CRP',                  'C-reactive protein (CRP)',    'blood', 'Yellow tube (serum)',  180,  false, true,  90000,  20),
    ('URINALYSIS',     'Urinalysis',           NULL,                          'urine', 'Urine cup',            60,   false, true,  40000,  30),
    ('GLUCOSE',        'Blood glucose',        NULL,                          'blood', 'Grey tube',            60,   true,  true,  35000,  40),
    ('STOOL',          'Stool exam',           NULL,                          'stool', 'Stool cup',            240,  false, true,  45000,  50),
    ('ALLERGEN_PANEL', 'Allergen panel',       NULL,                          'blood', 'Yellow tube (serum)',  2880, false, false, 850000, 60),
    ('DENGUE_NS1',     'Dengue NS1',           NULL,                          'blood', 'Yellow tube (serum)',  120,  false, true,  180000, 70),
    ('LFT',            'Liver function',       NULL,                          'blood', 'Yellow tube (serum)',  240,  true,  true,  120000, 80);

-- Tests without analytes (urinalysis, stool, dengue, allergen panel) are read by eye.
INSERT INTO lab_analytes (test_code, code, name, unit, ref_low, ref_high, sort_order) VALUES
    ('CBC',     'HGB', 'Hemoglobin',         'g/dL',     11,  14,  1),
    ('CBC',     'WBC', 'White blood cells',  'x10^3/uL', 6,   14,  2),
    ('CBC',     'PLT', 'Platelets',          'x10^3/uL', 150, 450, 3),
    ('CBC',     'HCT', 'Hematocrit',         '%',        33,  42,  4),
    ('CRP',     'CRP', 'C-reactive protein', 'mg/L',     0,   5,   1),
    ('GLUCOSE', 'GLU', 'Fasting glucose',    'mg/dL',    70,  100, 1),
    ('LFT',     'ALT', 'ALT',                'U/L',      5,   40,  1),
    ('LFT',     'AST', 'AST',                'U/L',      15,  60,  2);
