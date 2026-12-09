DROP INDEX IF EXISTS lab_results_order_idx;
DROP INDEX IF EXISTS lab_results_patient_resulted_idx;
DROP INDEX IF EXISTS lab_results_status_idx;
ALTER TABLE lab_results
    DROP CONSTRAINT IF EXISTS lab_results_review_chk,
    DROP COLUMN IF EXISTS interpretation,
    DROP COLUMN IF EXISTS reviewed_at,
    DROP COLUMN IF EXISTS reviewed_by,
    DROP COLUMN IF EXISTS entered_at,
    DROP COLUMN IF EXISTS entered_by,
    DROP COLUMN IF EXISTS resulted_at,
    DROP COLUMN IF EXISTS collected_at,
    DROP COLUMN IF EXISTS result_file_id,
    DROP COLUMN IF EXISTS lab_comment,
    DROP COLUMN IF EXISTS flag,
    DROP COLUMN IF EXISTS result_values;
