-- Labs (Phase 2 #21): result and review columns on lab_results (one row per ordered test, created by #20). Additive.
-- result_values is a snapshot: [{analyte_code, name, value, unit, ref_low, ref_high, flag}], so a later catalog change
-- never rewrites history. The visit hold of a result is read from its order (lab_orders.wait_for_visit), not copied.
ALTER TABLE lab_results
    ADD COLUMN result_values  jsonb       NOT NULL DEFAULT '[]'::jsonb CHECK (jsonb_typeof(result_values) = 'array'),
    ADD COLUMN flag           text        CHECK (flag IS NULL OR flag IN ('normal', 'abnormal')),
    ADD COLUMN lab_comment    text        NOT NULL DEFAULT '' CHECK (char_length(lab_comment) <= 2000),
    ADD COLUMN result_file_id uuid        REFERENCES files (id) ON DELETE RESTRICT,
    ADD COLUMN collected_at   timestamptz,
    ADD COLUMN resulted_at    timestamptz,
    ADD COLUMN entered_by     uuid        REFERENCES users (id) ON DELETE RESTRICT,
    ADD COLUMN entered_at     timestamptz,
    ADD COLUMN reviewed_by    uuid        REFERENCES users (id) ON DELETE RESTRICT,
    ADD COLUMN reviewed_at    timestamptz,
    ADD COLUMN interpretation text        NOT NULL DEFAULT '' CHECK (char_length(interpretation) <= 2000),
    ADD CONSTRAINT lab_results_review_chk CHECK ((reviewed_by IS NULL) = (reviewed_at IS NULL));

CREATE INDEX lab_results_status_idx ON lab_results (facility_id, status, resulted_at DESC);
CREATE INDEX lab_results_patient_resulted_idx ON lab_results (facility_id, patient_id, resulted_at DESC);
CREATE INDEX lab_results_order_idx ON lab_results (facility_id, order_id);
