-- Prescriptions (Phase 2 #22): drafts, items (including compound lines), signing with a gapless per-facility number,
-- and the status events. The pharmacy hand-off (#24) adds its own columns and tables. Additive.

-- Per facility and year counter of prescription numbers. Incrementing it inside the signing transaction serializes
-- concurrent signatures of one facility, so numbers are unique and gapless.
CREATE TABLE prescription_counters (
    facility_id uuid     NOT NULL REFERENCES facilities (id) ON DELETE CASCADE,
    year        smallint NOT NULL,
    last_value  integer  NOT NULL,
    PRIMARY KEY (facility_id, year)
);

CREATE TABLE prescriptions (
    id                   uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id          uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    patient_id           uuid        NOT NULL REFERENCES patients (id) ON DELETE RESTRICT,
    appointment_id       uuid        REFERENCES appointments (id) ON DELETE RESTRICT,
    doctor_user_id       uuid        NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    number               text,
    status               text        NOT NULL DEFAULT 'draft'
        CHECK (status IN ('draft', 'signed', 'sent_to_pharmacy', 'preparing', 'ready_for_pickup', 'returned_to_doctor', 'collected', 'void')),
    weight_kg            numeric(5,1) CHECK (weight_kg IS NULL OR weight_kg > 0),
    weight_source        text        CHECK (weight_source IS NULL OR weight_source IN ('measured', 'estimated', 'manual')),
    destination_kind     text        CHECK (destination_kind IS NULL OR destination_kind IN ('paper', 'pharmacy')),
    pharmacy_facility_id uuid        REFERENCES facilities (id) ON DELETE RESTRICT,
    pharmacy_name        text        CHECK (pharmacy_name IS NULL OR char_length(pharmacy_name) BETWEEN 1 AND 160),
    safety_snapshot      jsonb,
    signed_at            timestamptz,
    voided_at            timestamptz,
    voided_by            uuid        REFERENCES users (id) ON DELETE RESTRICT,
    void_reason          text        CHECK (void_reason IS NULL OR char_length(void_reason) BETWEEN 1 AND 200),
    created_at           timestamptz NOT NULL,
    updated_at           timestamptz NOT NULL,
    -- A draft has no number and no signature; everything else has both. A void prescription says who and why.
    CONSTRAINT prescriptions_signed_chk CHECK ((status = 'draft') = (number IS NULL) AND (status = 'draft') = (signed_at IS NULL)),
    CONSTRAINT prescriptions_void_chk CHECK ((status = 'void') = (voided_at IS NOT NULL) AND (voided_at IS NULL) = (void_reason IS NULL)
                                             AND (voided_at IS NULL) = (voided_by IS NULL)),
    CONSTRAINT prescriptions_destination_chk CHECK ((status = 'draft') = (destination_kind IS NULL)
                                                    AND COALESCE(destination_kind = 'pharmacy', false) = (pharmacy_facility_id IS NOT NULL)
                                                    AND COALESCE(destination_kind = 'pharmacy', false) = (pharmacy_name IS NOT NULL))
);
CREATE UNIQUE INDEX prescriptions_number_uidx ON prescriptions (facility_id, number) WHERE number IS NOT NULL;
CREATE INDEX prescriptions_patient_idx ON prescriptions (facility_id, patient_id, created_at DESC, id DESC);
CREATE INDEX prescriptions_doctor_idx ON prescriptions (facility_id, doctor_user_id, created_at DESC, id DESC);
CREATE INDEX prescriptions_visit_idx ON prescriptions (facility_id, appointment_id) WHERE appointment_id IS NOT NULL;
CREATE INDEX prescriptions_status_idx ON prescriptions (facility_id, status);

CREATE TABLE prescription_items (
    id              uuid     PRIMARY KEY DEFAULT gen_random_uuid(),
    prescription_id uuid     NOT NULL REFERENCES prescriptions (id) ON DELETE CASCADE,
    facility_id     uuid     NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    position        smallint NOT NULL CHECK (position >= 0),
    medicine_code   text     CHECK (medicine_code IS NULL OR medicine_code ~ '^[A-Z0-9_]{1,40}$'),
    name            text     NOT NULL CHECK (char_length(name) BETWEEN 1 AND 120),
    strength        text     CHECK (strength IS NULL OR char_length(strength) <= 80),
    dose            text     NOT NULL CHECK (char_length(dose) BETWEEN 1 AND 80),
    frequency       text     NOT NULL CHECK (char_length(frequency) BETWEEN 1 AND 120),
    doses_per_day   smallint CHECK (doses_per_day IS NULL OR doses_per_day BETWEEN 1 AND 24),
    duration        text     NOT NULL CHECK (char_length(duration) BETWEEN 1 AND 80),
    quantity        text     CHECK (quantity IS NULL OR char_length(quantity) <= 80),
    quantity_count  integer  CHECK (quantity_count IS NULL OR quantity_count BETWEEN 1 AND 10000),
    instructions    text     CHECK (instructions IS NULL OR char_length(instructions) <= 500),
    compound        jsonb    CHECK (compound IS NULL OR jsonb_typeof(compound) = 'object')
);
CREATE UNIQUE INDEX prescription_items_position_uidx ON prescription_items (prescription_id, position);
CREATE INDEX prescription_items_facility_idx ON prescription_items (facility_id, prescription_id);

CREATE TABLE prescription_events (
    id              bigserial   PRIMARY KEY,
    prescription_id uuid        NOT NULL REFERENCES prescriptions (id) ON DELETE CASCADE,
    facility_id     uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    status          text        NOT NULL,
    at              timestamptz NOT NULL,
    actor_id        uuid        REFERENCES users (id) ON DELETE SET NULL,
    note            text
);
CREATE INDEX prescription_events_idx ON prescription_events (prescription_id, id);

-- Signed means immutable. The service never tries to change a signed prescription, and the database refuses it too.
CREATE FUNCTION prescriptions_guard() RETURNS trigger LANGUAGE plpgsql AS $$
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
CREATE TRIGGER prescriptions_guard BEFORE UPDATE OR DELETE ON prescriptions
    FOR EACH ROW EXECUTE FUNCTION prescriptions_guard();

CREATE FUNCTION prescription_items_guard() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE parent text;
BEGIN
    IF TG_OP = 'INSERT' THEN
        SELECT status INTO parent FROM prescriptions WHERE id = NEW.prescription_id;
    ELSE
        -- A cascade from deleting a draft finds no parent row any more.
        SELECT status INTO parent FROM prescriptions WHERE id = OLD.prescription_id;
    END IF;
    IF parent IS NOT NULL AND parent <> 'draft' THEN
        RAISE EXCEPTION 'the lines of a signed prescription cannot change' USING ERRCODE = '23514';
    END IF;
    IF TG_OP = 'DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER prescription_items_guard BEFORE INSERT OR UPDATE OR DELETE ON prescription_items
    FOR EACH ROW EXECUTE FUNCTION prescription_items_guard();

CREATE FUNCTION prescription_events_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'prescription events are append-only' USING ERRCODE = '23514';
END $$;
CREATE TRIGGER prescription_events_guard BEFORE UPDATE ON prescription_events
    FOR EACH ROW EXECUTE FUNCTION prescription_events_guard();
