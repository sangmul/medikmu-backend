-- BPJS card status cache (Phase 3 #38). One row per family member: what the BPJS integration said and when. The card number is
-- not copied here: a hash of it ties the row to the number it was checked for, so changing the card makes the row stale.
CREATE TABLE bpjs_status (
    family_member_id uuid        PRIMARY KEY REFERENCES family_members (id) ON DELETE CASCADE,
    number_hash      bytea       NOT NULL,
    active           boolean     NOT NULL,
    status_text      text        NOT NULL CHECK (char_length(status_text) <= 60),
    source           text        NOT NULL CHECK (char_length(source) <= 40),
    checked_at       timestamptz NOT NULL
);
