-- Accounting (Phase 5 #45). The journal is derived from source records; only manual entries (and reversals), day closes and BPJS
-- claims are stored. Money is integer rupiah. Facility scoped. Manual entries and day closes are append-only (database guard).

CREATE FUNCTION accounting_append_only() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% is append-only', TG_TABLE_NAME;
END;
$$;

CREATE TABLE journal_manual_entries (
    id          uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    at          timestamptz NOT NULL,
    memo        text        NOT NULL,
    ref         text        NOT NULL DEFAULT '',
    reverses    text,
    created_by  uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX journal_manual_entries_at_idx ON journal_manual_entries (facility_id, at);
-- An entry is reversed at most once.
CREATE UNIQUE INDEX journal_manual_entries_reverses_uidx ON journal_manual_entries (facility_id, reverses) WHERE reverses IS NOT NULL;
CREATE TRIGGER journal_manual_entries_no_change BEFORE UPDATE OR DELETE ON journal_manual_entries
    FOR EACH ROW EXECUTE FUNCTION accounting_append_only();

CREATE TABLE journal_manual_lines (
    entry_id    uuid   NOT NULL REFERENCES journal_manual_entries (id) ON DELETE RESTRICT,
    facility_id uuid   NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    position    int    NOT NULL,
    account     text   NOT NULL,
    debit       bigint NOT NULL DEFAULT 0 CHECK (debit >= 0),
    credit      bigint NOT NULL DEFAULT 0 CHECK (credit >= 0),
    PRIMARY KEY (entry_id, position),
    CHECK (debit = 0 OR credit = 0)
);
CREATE TRIGGER journal_manual_lines_no_change BEFORE UPDATE OR DELETE ON journal_manual_lines
    FOR EACH ROW EXECUTE FUNCTION accounting_append_only();

CREATE TABLE day_closes (
    id            uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id   uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    close_date    date        NOT NULL,
    closed_at     timestamptz NOT NULL DEFAULT now(),
    closed_by     uuid        REFERENCES users (id) ON DELETE SET NULL,
    expected_cash bigint      NOT NULL,
    counted_cash  bigint      NOT NULL CHECK (counted_cash >= 0),
    difference    bigint      NOT NULL,
    reason        text        NOT NULL DEFAULT '',
    fees          bigint      NOT NULL CHECK (fees >= 0),
    needs_review  boolean     NOT NULL
);
CREATE UNIQUE INDEX day_closes_date_uidx ON day_closes (facility_id, close_date);
CREATE TRIGGER day_closes_no_change BEFORE UPDATE OR DELETE ON day_closes
    FOR EACH ROW EXECUTE FUNCTION accounting_append_only();

CREATE TABLE claim_counters (
    facility_id uuid   NOT NULL REFERENCES facilities (id) ON DELETE CASCADE,
    year        int    NOT NULL,
    value       bigint NOT NULL DEFAULT 0,
    PRIMARY KEY (facility_id, year)
);

CREATE TABLE bpjs_claims (
    id           uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id  uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    number       text        NOT NULL,
    status       text        NOT NULL CHECK (status IN ('draft', 'submitted', 'paid')),
    total        bigint      NOT NULL CHECK (total >= 0),
    date_from    date        NOT NULL,
    date_to      date        NOT NULL,
    created_by   uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    submitted_at timestamptz,
    paid_at      timestamptz,
    reference    text        NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX bpjs_claims_number_uidx ON bpjs_claims (facility_id, number);
CREATE INDEX bpjs_claims_list_idx ON bpjs_claims (facility_id, created_at DESC, id);
CREATE INDEX bpjs_claims_paid_idx ON bpjs_claims (facility_id, paid_at) WHERE paid_at IS NOT NULL;

CREATE TABLE bpjs_claim_items (
    claim_id    uuid   NOT NULL REFERENCES bpjs_claims (id) ON DELETE CASCADE,
    facility_id uuid   NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    position    int    NOT NULL,
    kind        text   NOT NULL CHECK (kind IN ('bill', 'pharmacy_sale')),
    item_id     text   NOT NULL,
    label       text   NOT NULL,
    amount      bigint NOT NULL CHECK (amount >= 0),
    item_date   date   NOT NULL,
    dx          jsonb  NOT NULL DEFAULT '[]',
    PRIMARY KEY (claim_id, position)
);
-- An item is in at most one claim.
CREATE UNIQUE INDEX bpjs_claim_items_item_uidx ON bpjs_claim_items (facility_id, kind, item_id);
