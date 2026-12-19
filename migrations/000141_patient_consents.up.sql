-- Patient consents (#51): legal evidence. Rows are immutable except the three withdrawal columns, which are set once.
CREATE TABLE patient_consents (
    id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id      uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    patient_id       uuid        NOT NULL REFERENCES patients (id) ON DELETE RESTRICT,
    type             text        NOT NULL CHECK (type IN ('treatment', 'data_sharing', 'immunization', 'procedure', 'telemedicine')),
    scope            text,
    given_by         text        NOT NULL,
    relation         text        NOT NULL CHECK (relation IN ('Patient', 'Parent', 'Guardian', 'Spouse', 'Other')),
    statement        text        NOT NULL,
    signature        text        NOT NULL,
    witness          text        NOT NULL,
    consent_date     date        NOT NULL,
    at               timestamptz NOT NULL DEFAULT now(),
    until            date,
    recorded_by      uuid REFERENCES users (id) ON DELETE SET NULL,
    withdrawn_at     timestamptz,
    withdrawn_by     uuid REFERENCES users (id) ON DELETE SET NULL,
    withdrawn_reason text,
    CHECK ((withdrawn_at IS NULL) = (withdrawn_reason IS NULL))
);
CREATE INDEX patient_consents_patient ON patient_consents (facility_id, patient_id, at DESC, id DESC);
CREATE INDEX patient_consents_register ON patient_consents (facility_id, at DESC, id DESC);

CREATE FUNCTION patient_consents_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'patient_consents rows cannot be deleted';
    END IF;
    IF OLD.withdrawn_at IS NOT NULL THEN
        RAISE EXCEPTION 'a withdrawn consent cannot be changed';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR NEW.facility_id IS DISTINCT FROM OLD.facility_id OR NEW.patient_id IS DISTINCT FROM OLD.patient_id
        OR NEW.type IS DISTINCT FROM OLD.type OR NEW.scope IS DISTINCT FROM OLD.scope OR NEW.given_by IS DISTINCT FROM OLD.given_by
        OR NEW.relation IS DISTINCT FROM OLD.relation OR NEW.statement IS DISTINCT FROM OLD.statement OR NEW.signature IS DISTINCT FROM OLD.signature
        OR NEW.witness IS DISTINCT FROM OLD.witness OR NEW.consent_date IS DISTINCT FROM OLD.consent_date OR NEW.at IS DISTINCT FROM OLD.at
        OR NEW.until IS DISTINCT FROM OLD.until OR NEW.recorded_by IS DISTINCT FROM OLD.recorded_by THEN
        RAISE EXCEPTION 'patient_consents rows are immutable; withdraw instead';
    END IF;
    RETURN NEW;
END $$;

CREATE TRIGGER patient_consents_guard BEFORE UPDATE OR DELETE ON patient_consents
    FOR EACH ROW EXECUTE FUNCTION patient_consents_guard();
