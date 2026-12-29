DROP TABLE IF EXISTS practitioner_credentials;
DROP TABLE IF EXISTS facility_settings;
DROP TABLE IF EXISTS facility_documents;
ALTER TABLE facilities
    DROP COLUMN IF EXISTS departments, DROP COLUMN IF EXISTS specialties, DROP COLUMN IF EXISTS services,
    DROP COLUMN IF EXISTS verification_status, DROP COLUMN IF EXISTS logo_file_id, DROP COLUMN IF EXISTS apj_name,
    DROP COLUMN IF EXISTS sia_number, DROP COLUMN IF EXISTS admin_contact_email, DROP COLUMN IF EXISTS admin_contact_name,
    DROP COLUMN IF EXISTS beds, DROP COLUMN IF EXISTS hospital_class, DROP COLUMN IF EXISTS facility_code,
    DROP COLUMN IF EXISTS pic_sip_number, DROP COLUMN IF EXISTS pic_name, DROP COLUMN IF EXISTS operating_permit_number,
    DROP COLUMN IF EXISTS postal_code, DROP COLUMN IF EXISTS city, DROP COLUMN IF EXISTS email, DROP COLUMN IF EXISTS clinic_class;
ALTER TABLE facilities DROP CONSTRAINT facilities_kind_check;
ALTER TABLE facilities ADD CONSTRAINT facilities_kind_check CHECK (kind IN ('solo_doctor', 'clinic', 'hospital'));
