DROP INDEX IF EXISTS prescriptions_pharmacy_idx;
ALTER TABLE prescriptions DROP CONSTRAINT IF EXISTS prescriptions_collected_chk;
ALTER TABLE prescriptions DROP CONSTRAINT IF EXISTS prescriptions_pharmacy_chk;
ALTER TABLE prescriptions
    DROP COLUMN IF EXISTS dispensed_by, DROP COLUMN IF EXISTS collector_name, DROP COLUMN IF EXISTS collected_by_kind,
    DROP COLUMN IF EXISTS collected_at, DROP COLUMN IF EXISTS pharmacy_note, DROP COLUMN IF EXISTS return_reason,
    DROP COLUMN IF EXISTS ready_at, DROP COLUMN IF EXISTS verified_at, DROP COLUMN IF EXISTS verified_by, DROP COLUMN IF EXISTS sent_at;
ALTER TABLE facility_settings DROP COLUMN IF EXISTS accepts_prescriptions;

CREATE OR REPLACE FUNCTION prescriptions_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        IF OLD.status <> 'draft' THEN
            RAISE EXCEPTION 'a signed prescription cannot be deleted' USING ERRCODE = '23514';
        END IF;
        RETURN OLD;
    END IF;
    IF OLD.status <> 'draft' AND (NEW.facility_id, NEW.patient_id, NEW.appointment_id, NEW.doctor_user_id, NEW.weight_kg, NEW.weight_source, NEW.created_at)
        IS DISTINCT FROM (OLD.facility_id, OLD.patient_id, OLD.appointment_id, OLD.doctor_user_id, OLD.weight_kg, OLD.weight_source, OLD.created_at) THEN
        RAISE EXCEPTION 'a signed prescription cannot be edited' USING ERRCODE = '23514';
    END IF;
    IF OLD.status <> 'draft' AND OLD.number IS DISTINCT FROM NEW.number THEN
        RAISE EXCEPTION 'the number of a signed prescription cannot change' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END $$;

CREATE OR REPLACE FUNCTION prescription_items_guard() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE parent text;
BEGIN
    IF TG_OP = 'INSERT' THEN
        SELECT status INTO parent FROM prescriptions WHERE id = NEW.prescription_id;
    ELSE
        SELECT status INTO parent FROM prescriptions WHERE id = OLD.prescription_id;
    END IF;
    IF parent IS NOT NULL AND parent <> 'draft' THEN
        RAISE EXCEPTION 'the lines of a signed prescription cannot change' USING ERRCODE = '23514';
    END IF;
    IF TG_OP = 'DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
END $$;
