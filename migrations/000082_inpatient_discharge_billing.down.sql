DROP TABLE IF EXISTS admission_discharge;
ALTER TABLE admissions DROP COLUMN IF EXISTS bpjs;
ALTER TABLE admissions DROP COLUMN IF EXISTS charged_days;
-- Only visit bills can be restored to the old shape.
DELETE FROM bill_lines WHERE bill_id IN (SELECT id FROM bills WHERE visit_ref_type <> 'visit' OR patient_id IS NULL);
DELETE FROM bills WHERE visit_ref_type <> 'visit' OR patient_id IS NULL;
ALTER TABLE bills ALTER COLUMN patient_id SET NOT NULL;
ALTER TABLE bills DROP COLUMN IF EXISTS visit_ref_type;
ALTER TABLE bills ADD CONSTRAINT bills_visit_id_fkey FOREIGN KEY (visit_id) REFERENCES appointments (id) ON DELETE RESTRICT;
