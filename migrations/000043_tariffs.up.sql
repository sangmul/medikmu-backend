-- Billing tariffs (Phase 4 #40): each doctor's consultation fee list, the clinic's lab prices and its letter fees.
-- Facility scoped. A price is copied onto bill_lines at charge time, so changing it never touches an existing bill.
CREATE TABLE doctor_consultation_fees (
    id             uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id    uuid        NOT NULL REFERENCES facilities (id) ON DELETE CASCADE,
    user_id        uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    code           text        NOT NULL CHECK (code IN ('consultation', 'follow_up', 'vaccination', 'home_visit', 'other')),
    name           text        NOT NULL CHECK (char_length(name) BETWEEN 2 AND 80),
    length_minutes integer     NOT NULL CHECK (length_minutes BETWEEN 5 AND 240),
    amount         bigint      NOT NULL CHECK (amount BETWEEN 10000 AND 100000000),
    position       integer     NOT NULL,
    updated_at     timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX doctor_consultation_fees_idx ON doctor_consultation_fees (facility_id, user_id, position);

CREATE TABLE lab_tariffs (
    facility_id uuid        NOT NULL REFERENCES facilities (id) ON DELETE CASCADE,
    test_code   text        NOT NULL REFERENCES lab_tests (code) ON DELETE CASCADE,
    amount      bigint      NOT NULL CHECK (amount >= 1000 AND amount <= 100000000),
    updated_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (facility_id, test_code)
);

CREATE TABLE document_fees (
    facility_id uuid        NOT NULL REFERENCES facilities (id) ON DELETE CASCADE,
    kind        text        NOT NULL CHECK (kind IN ('sick_leave', 'health_cert', 'referral', 'control')),
    amount      bigint      NOT NULL CHECK (amount BETWEEN 0 AND 10000000),
    updated_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (facility_id, kind)
);

-- The recap groups paid bills by the Jakarta day of paid_at.
CREATE INDEX bill_payments_paid_idx ON bill_payments (facility_id, paid_at);
