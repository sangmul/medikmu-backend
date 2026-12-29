DROP TABLE IF EXISTS supplier_invoices;
DROP TABLE IF EXISTS delivery_problems;
DROP TABLE IF EXISTS supplier_credits;
DROP TABLE IF EXISTS credit_counters;
DROP TABLE IF EXISTS po_receipts;
DROP INDEX IF EXISTS batches_po_idx;
ALTER TABLE batches DROP COLUMN IF EXISTS po_id;
