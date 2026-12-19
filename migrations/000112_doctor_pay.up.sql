-- Doctor pay (Phase 5 #47): the clinic's pay rules and each doctor's monthly payout. Money is integer rupiah; shares are
-- percentages with two decimals. Earnings are computed live from bills until a month is set aside; the payout row then freezes them.
CREATE TABLE pay_rules (
    facility_id     uuid          PRIMARY KEY REFERENCES facilities (id) ON DELETE CASCADE,
    consult_share   numeric(5, 2) NOT NULL CHECK (consult_share BETWEEN 0 AND 100),
    procedure_share numeric(5, 2) NOT NULL CHECK (procedure_share BETWEEN 0 AND 100),
    tax_rate        numeric(5, 2) NOT NULL CHECK (tax_rate BETWEEN 0 AND 50),
    payout_day      smallint      NOT NULL CHECK (payout_day BETWEEN 1 AND 28),
    bank            jsonb         NOT NULL DEFAULT '{}',
    updated_by      uuid          REFERENCES users (id) ON DELETE SET NULL,
    updated_at      timestamptz   NOT NULL DEFAULT now()
);

CREATE TABLE doctor_payouts (
    id          uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    doctor_id   uuid        NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    month       text        NOT NULL CHECK (month ~ '^[0-9]{4}-(0[1-9]|1[0-2])$'),
    earned      bigint      NOT NULL CHECK (earned > 0),
    tax         bigint      NOT NULL CHECK (tax >= 0),
    net         bigint      NOT NULL CHECK (net >= 0),
    accrued_at  timestamptz NOT NULL DEFAULT now(),
    accrued_by  uuid        REFERENCES users (id) ON DELETE SET NULL,
    paid_at     timestamptz,
    paid_by     uuid        REFERENCES users (id) ON DELETE SET NULL,
    CHECK (earned = tax + net),
    CHECK (paid_at IS NOT NULL OR paid_by IS NULL)
);
-- A doctor's month is set aside once.
CREATE UNIQUE INDEX doctor_payouts_month_uidx ON doctor_payouts (facility_id, doctor_id, month);
CREATE INDEX doctor_payouts_list_idx ON doctor_payouts (facility_id, accrued_at DESC, id);

-- The amounts never change and a payout is never removed; only the payment is recorded, once.
CREATE FUNCTION doctor_payouts_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'doctor_payouts is append-only';
    END IF;
    IF NEW.facility_id <> OLD.facility_id OR NEW.doctor_id <> OLD.doctor_id OR NEW.month <> OLD.month OR NEW.earned <> OLD.earned
       OR NEW.tax <> OLD.tax OR NEW.net <> OLD.net OR NEW.accrued_at <> OLD.accrued_at OR OLD.paid_at IS NOT NULL THEN
        RAISE EXCEPTION 'a payout cannot be changed once set aside, except to record its payment once';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER doctor_payouts_guard BEFORE UPDATE OR DELETE ON doctor_payouts
    FOR EACH ROW EXECUTE FUNCTION doctor_payouts_guard();
