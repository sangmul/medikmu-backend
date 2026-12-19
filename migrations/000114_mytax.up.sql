-- MyTax (Phase 5 #49): a practitioner's own yearly tax-return worksheet.
-- Personal data: keyed by user only, with no facility_id on purpose, so no facility-scoped query can ever reach it. Every statement
-- in the module filters by the caller's own user id; nothing takes another user's id. The worksheet is stored sealed (AES-256-GCM
-- under the app key, user and year bound as additional data); only the version and the handover date stay readable.
CREATE TABLE mytax_returns (
    user_id         uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    year            smallint    NOT NULL CHECK (year BETWEEN 2000 AND 2200),
    data            bytea       NOT NULL,
    version         integer     NOT NULL CHECK (version >= 1),
    handed_over_at  date,
    updated_at      timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, year)
);
