-- Tax center (Phase 5 #48): rules, doctors' tax IDs, withholding slips, tax payments, filings and ticks.
-- The rules hold no tax knowledge: every due date is data and counts as verified only once a source is written down.
CREATE TABLE tax_rules (
    facility_id uuid        NOT NULL REFERENCES facilities (id) ON DELETE CASCADE,
    rule_id     text        NOT NULL CHECK (rule_id IN ('pph21_pay', 'pph21_return', 'slips', 'annual', 'ppn')),
    due_day     smallint    CHECK (due_day BETWEEN 1 AND 31),
    month       smallint    CHECK (month BETWEEN 1 AND 12),
    source      text        CHECK (char_length(source) <= 200),
    registered  boolean,
    updated_by  uuid        REFERENCES users (id) ON DELETE SET NULL,
    updated_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (facility_id, rule_id)
);

-- A doctor's tax ID belongs to the person, not to a facility: it is shared with MyTax. It is stored encrypted
-- (AES-256-GCM with the app key, the user id bound as additional data) and never returned in full to anyone but the admin.
CREATE TABLE user_tax_ids (
    user_id    uuid        PRIMARY KEY REFERENCES users (id) ON DELETE CASCADE,
    sealed     bytea       NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE tax_slips (
    facility_id uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    doctor_id   uuid        NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    year        smallint    NOT NULL CHECK (year BETWEEN 2000 AND 2200),
    sent_at     timestamptz NOT NULL DEFAULT now(),
    sent_by     uuid        REFERENCES users (id) ON DELETE SET NULL,
    PRIMARY KEY (facility_id, doctor_id, year)
);

-- The tax held back for a month is paid once. The row is never changed or removed; the journal entry is derived from it.
CREATE TABLE tax_payments (
    id          uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    month       text        NOT NULL CHECK (month ~ '^[0-9]{4}-(0[1-9]|1[0-2])$'),
    amount      bigint      NOT NULL CHECK (amount > 0),
    paid_at     timestamptz NOT NULL DEFAULT now(),
    paid_by     uuid        REFERENCES users (id) ON DELETE SET NULL,
    reference   text        NOT NULL DEFAULT '' CHECK (char_length(reference) <= 100),
    UNIQUE (facility_id, month)
);
CREATE INDEX tax_payments_paid_idx ON tax_payments (facility_id, paid_at);
CREATE TRIGGER tax_payments_append_only BEFORE UPDATE OR DELETE ON tax_payments
    FOR EACH ROW EXECUTE FUNCTION accounting_append_only();

CREATE FUNCTION tax_payments_refuse_locked() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    zone text;
    m    text;
BEGIN
    SELECT timezone INTO zone FROM facilities WHERE id = NEW.facility_id;
    m := to_char(NEW.paid_at AT TIME ZONE COALESCE(zone, 'Asia/Jakarta'), 'YYYY-MM');
    IF EXISTS (SELECT 1 FROM month_closes WHERE facility_id = NEW.facility_id AND month = m AND locked_at IS NOT NULL) THEN
        RAISE EXCEPTION 'month % is locked', m;
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER tax_payments_locked BEFORE INSERT ON tax_payments
    FOR EACH ROW EXECUTE FUNCTION tax_payments_refuse_locked();

CREATE TABLE tax_filings (
    facility_id uuid        NOT NULL REFERENCES facilities (id) ON DELETE CASCADE,
    key         text        NOT NULL CHECK (key ~ '^(pph21-return|ppn):[0-9]{4}-(0[1-9]|1[0-2])$' OR key ~ '^(annual|ppn):[0-9]{4}$'),
    filed_at    timestamptz NOT NULL DEFAULT now(),
    filed_by    uuid        REFERENCES users (id) ON DELETE SET NULL,
    reference   text        NOT NULL DEFAULT '' CHECK (char_length(reference) <= 100),
    PRIMARY KEY (facility_id, key)
);

CREATE TABLE tax_ticks (
    facility_id uuid        NOT NULL REFERENCES facilities (id) ON DELETE CASCADE,
    key         text        NOT NULL CHECK (key ~ '^vouchers:[0-9]{4}-(0[1-9]|1[0-2])$'),
    ticked_by   uuid        REFERENCES users (id) ON DELETE SET NULL,
    ticked_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (facility_id, key)
);
