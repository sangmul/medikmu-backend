-- Pharmacy hand-off (Phase 2 #24): the columns a prescription gains once it is sent to a pharmacy, the opt-in of a
-- pharmacy facility to receive prescriptions, and the edit window of a prescription the pharmacy returned. Additive.

ALTER TABLE facility_settings ADD COLUMN accepts_prescriptions boolean NOT NULL DEFAULT false;

ALTER TABLE prescriptions
    ADD COLUMN sent_at           timestamptz,
    ADD COLUMN verified_by       uuid REFERENCES users (id) ON DELETE SET NULL,
    ADD COLUMN verified_at       timestamptz,
    ADD COLUMN ready_at          timestamptz,
    ADD COLUMN return_reason     text CHECK (return_reason IS NULL OR char_length(return_reason) BETWEEN 1 AND 300),
    ADD COLUMN pharmacy_note     text CHECK (pharmacy_note IS NULL OR char_length(pharmacy_note) BETWEEN 1 AND 500),
    ADD COLUMN collected_at      timestamptz,
    ADD COLUMN collected_by_kind text CHECK (collected_by_kind IS NULL OR collected_by_kind IN ('patient_or_guardian', 'other')),
    ADD COLUMN collector_name    text CHECK (collector_name IS NULL OR char_length(collector_name) BETWEEN 3 AND 120),
    ADD COLUMN dispensed_by      uuid REFERENCES users (id) ON DELETE SET NULL;

-- Rows sent before this migration have no sent_at: use the signature time.
UPDATE prescriptions SET sent_at = signed_at WHERE status <> 'draft' AND destination_kind = 'pharmacy';

-- A prescription at a pharmacy (or past it) always has a pharmacy destination and a sent_at.
ALTER TABLE prescriptions ADD CONSTRAINT prescriptions_pharmacy_chk CHECK (
    status NOT IN ('sent_to_pharmacy', 'preparing', 'ready_for_pickup', 'returned_to_doctor', 'collected')
    OR (destination_kind = 'pharmacy' AND sent_at IS NOT NULL));
ALTER TABLE prescriptions ADD CONSTRAINT prescriptions_collected_chk CHECK (
    (status = 'collected') = (collected_at IS NOT NULL) AND (collected_at IS NULL) = (collected_by_kind IS NULL)
    AND (collected_by_kind = 'other') = (collector_name IS NOT NULL));

-- The pharmacy queue: what is addressed to one pharmacy facility, newest first.
CREATE INDEX prescriptions_pharmacy_idx ON prescriptions (pharmacy_facility_id, status, sent_at DESC, id DESC)
    WHERE pharmacy_facility_id IS NOT NULL;

-- Signed means immutable, except that a prescription the pharmacy returned can be corrected by its doctor: its lines,
-- weight and visit may change until it is sent again. Nothing else about it ever changes.
CREATE OR REPLACE FUNCTION prescriptions_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        IF OLD.status <> 'draft' THEN
            RAISE EXCEPTION 'a signed prescription cannot be deleted' USING ERRCODE = '23514';
        END IF;
        RETURN OLD;
    END IF;
    IF OLD.status NOT IN ('draft', 'returned_to_doctor') AND (NEW.facility_id, NEW.patient_id, NEW.appointment_id, NEW.doctor_user_id, NEW.weight_kg, NEW.weight_source, NEW.created_at)
        IS DISTINCT FROM (OLD.facility_id, OLD.patient_id, OLD.appointment_id, OLD.doctor_user_id, OLD.weight_kg, OLD.weight_source, OLD.created_at) THEN
        RAISE EXCEPTION 'a signed prescription cannot be edited' USING ERRCODE = '23514';
    END IF;
    IF OLD.status = 'returned_to_doctor' AND (NEW.facility_id, NEW.patient_id, NEW.doctor_user_id, NEW.created_at)
        IS DISTINCT FROM (OLD.facility_id, OLD.patient_id, OLD.doctor_user_id, OLD.created_at) THEN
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
        -- A cascade from deleting a draft finds no parent row any more.
        SELECT status INTO parent FROM prescriptions WHERE id = OLD.prescription_id;
    END IF;
    IF parent IS NOT NULL AND parent NOT IN ('draft', 'returned_to_doctor') THEN
        RAISE EXCEPTION 'the lines of a signed prescription cannot change' USING ERRCODE = '23514';
    END IF;
    IF TG_OP = 'DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
END $$;
