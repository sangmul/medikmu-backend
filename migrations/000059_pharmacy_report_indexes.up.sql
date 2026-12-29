-- Pharmacy reports (Phase 5 #63): the aggregates filter on the sale and return time per facility.
CREATE INDEX IF NOT EXISTS sales_facility_at_idx ON sales (facility_id, at);
CREATE INDEX IF NOT EXISTS sale_returns_facility_at_idx ON sale_returns (facility_id, at);
CREATE INDEX IF NOT EXISTS batches_expiry_idx ON batches (facility_id, expiry, id) WHERE qty > 0;
