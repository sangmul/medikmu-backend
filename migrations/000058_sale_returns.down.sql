DROP TABLE IF EXISTS sale_return_items;
DROP TABLE IF EXISTS sale_returns;
ALTER TABLE sales DROP COLUMN IF EXISTS patient_id;
