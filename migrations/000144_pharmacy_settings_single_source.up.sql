-- The pharmacy billing mode and the pharmacist-only switch were stored twice: facility_settings (PUT /facilities/current/settings, what the
-- web saves) and pharmacy_settings (PUT /pharmacy/settings, what dispensing read). The pharmacy module now reads and writes facility_settings.
-- Carry over what was saved only through the pharmacy endpoint (the newer row wins). pharmacy_settings stays, unused, for rollback.
INSERT INTO facility_settings (facility_id, pharmacy_billing, pharmacist_required, updated_by, updated_at)
SELECT facility_id, pharmacy_billing, pharmacist_required, updated_by, updated_at FROM pharmacy_settings
ON CONFLICT (facility_id) DO UPDATE SET pharmacy_billing = EXCLUDED.pharmacy_billing, pharmacist_required = EXCLUDED.pharmacist_required,
    updated_by = EXCLUDED.updated_by, updated_at = EXCLUDED.updated_at
WHERE EXCLUDED.updated_at > facility_settings.updated_at;
