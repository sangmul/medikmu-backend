DROP INDEX IF EXISTS appointments_booker_created_idx;
DROP INDEX IF EXISTS appointments_booker_idx;
ALTER TABLE appointments DROP COLUMN IF EXISTS fee_amount, DROP COLUMN IF EXISTS reason_note, DROP COLUMN IF EXISTS reason_code;
