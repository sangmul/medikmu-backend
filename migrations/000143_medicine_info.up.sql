-- Patient-facing medicine text (#121). Kept apart from `medicines` (the prescribing formulary) because it comes from a licensed
-- or pharmacist-reviewed source, never from us. A row is 'pending' when imported and is shown to patients only once a named
-- reviewer has marked it 'reviewed'. Re-importing a code resets it to 'pending'. Plain-language text only: no dosing tables.
CREATE TABLE medicine_info (
    code               text PRIMARY KEY REFERENCES medicines (code) ON DELETE CASCADE,
    brand_examples     text[]      NOT NULL DEFAULT '{}',
    indications        text        CHECK (indications IS NULL OR char_length(indications) <= 1000),
    how_to_take        text        CHECK (how_to_take IS NULL OR char_length(how_to_take) <= 1000),
    warnings           text[]      NOT NULL DEFAULT '{}',
    side_effects       text[]      NOT NULL DEFAULT '{}',
    interactions       jsonb       NOT NULL DEFAULT '[]' CHECK (jsonb_typeof(interactions) = 'array'),
    storage            text        CHECK (storage IS NULL OR char_length(storage) <= 500),
    pregnancy_category text        CHECK (pregnancy_category IS NULL OR pregnancy_category IN ('A', 'B', 'C', 'D', 'X')),
    prescription_only  boolean,
    source             text        NOT NULL CHECK (char_length(source) BETWEEN 1 AND 120),
    review_status      text        NOT NULL DEFAULT 'pending' CHECK (review_status IN ('pending', 'reviewed')),
    imported_at        timestamptz NOT NULL DEFAULT now(),
    reviewed_by        text        CHECK (reviewed_by IS NULL OR char_length(reviewed_by) BETWEEN 1 AND 120),
    reviewed_at        timestamptz,
    CONSTRAINT medicine_info_review_complete CHECK (
        (review_status = 'pending' AND reviewed_by IS NULL AND reviewed_at IS NULL)
        OR (review_status = 'reviewed' AND reviewed_by IS NOT NULL AND reviewed_at IS NOT NULL))
);
CREATE INDEX medicine_info_pending_idx ON medicine_info (code) WHERE review_status = 'pending';
