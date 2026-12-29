-- Quality (#52): incident reports, hand hygiene rounds and the medical waste log. Append-only: only the workflow columns move.
CREATE TABLE incident_counters (
    facility_id uuid    NOT NULL REFERENCES facilities (id) ON DELETE CASCADE,
    year        integer NOT NULL,
    value       integer NOT NULL,
    PRIMARY KEY (facility_id, year)
);

CREATE TABLE incidents (
    id                       uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id              uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    number                   text        NOT NULL,
    incident_date            date        NOT NULL,
    incident_time            time,
    reported_at              timestamptz NOT NULL DEFAULT now(),
    reported_by              uuid REFERENCES users (id) ON DELETE SET NULL,
    type                     text        NOT NULL CHECK (type IN ('KTD', 'KTC', 'KNC', 'KPC', 'Sentinel')),
    category                 text        NOT NULL CHECK (category IN ('Medication', 'Patient identification', 'Fall', 'Procedure or treatment', 'Lab or specimen',
                                                                     'Documentation or consent', 'Equipment', 'Needle-stick or body-fluid exposure', 'Other')),
    grade                    text        NOT NULL CHECK (grade IN ('blue', 'green', 'yellow', 'red')),
    location                 text        NOT NULL,
    patient_id               uuid REFERENCES patients (id) ON DELETE RESTRICT,
    description              text        NOT NULL,
    immediate_action         text        NOT NULL,
    due_date                 date        NOT NULL,
    status                   text        NOT NULL DEFAULT 'reported' CHECK (status IN ('reported', 'investigating', 'closed')),
    investigation_started_at timestamptz,
    investigation_by         uuid REFERENCES users (id) ON DELETE SET NULL,
    closed_at                timestamptz,
    closed_by                uuid REFERENCES users (id) ON DELETE SET NULL,
    root_cause               text,
    corrective_action        text,
    UNIQUE (facility_id, number),
    CHECK (type <> 'KPC' OR patient_id IS NULL)
);
CREATE INDEX incidents_register ON incidents (facility_id, incident_date DESC, id DESC);

CREATE FUNCTION incidents_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'incidents cannot be deleted';
    END IF;
    IF OLD.status = 'closed' THEN
        RAISE EXCEPTION 'a closed incident cannot change';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR NEW.facility_id IS DISTINCT FROM OLD.facility_id OR NEW.number IS DISTINCT FROM OLD.number
        OR NEW.incident_date IS DISTINCT FROM OLD.incident_date OR NEW.incident_time IS DISTINCT FROM OLD.incident_time
        OR NEW.reported_at IS DISTINCT FROM OLD.reported_at OR NEW.reported_by IS DISTINCT FROM OLD.reported_by OR NEW.type IS DISTINCT FROM OLD.type
        OR NEW.category IS DISTINCT FROM OLD.category OR NEW.grade IS DISTINCT FROM OLD.grade OR NEW.location IS DISTINCT FROM OLD.location
        OR NEW.patient_id IS DISTINCT FROM OLD.patient_id OR NEW.description IS DISTINCT FROM OLD.description
        OR NEW.immediate_action IS DISTINCT FROM OLD.immediate_action OR NEW.due_date IS DISTINCT FROM OLD.due_date THEN
        RAISE EXCEPTION 'an incident report is not edited; only its workflow advances';
    END IF;
    IF NOT ((OLD.status = 'reported' AND NEW.status = 'investigating') OR (OLD.status = 'investigating' AND NEW.status = 'closed')) THEN
        RAISE EXCEPTION 'an incident moves reported, investigating, closed, in that order';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER incidents_guard BEFORE UPDATE OR DELETE ON incidents FOR EACH ROW EXECUTE FUNCTION incidents_guard();

CREATE TABLE hand_hygiene_audits (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    audit_date  date        NOT NULL,
    unit        text        NOT NULL CHECK (unit IN ('Registration', 'Consulting room', 'Treatment room', 'Emergency', 'Laboratory', 'Pharmacy', 'Immunization', 'Dental')),
    observer    text        NOT NULL,
    observed    integer     NOT NULL CHECK (observed >= 1),
    compliant   integer     NOT NULL,
    notes       text,
    recorded_by uuid REFERENCES users (id) ON DELETE SET NULL,
    recorded_at timestamptz NOT NULL DEFAULT now(),
    CHECK (compliant BETWEEN 0 AND observed)
);
CREATE INDEX hand_hygiene_audits_register ON hand_hygiene_audits (facility_id, audit_date DESC, id DESC);

CREATE FUNCTION append_only_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% rows are append-only', TG_TABLE_NAME;
END $$;
CREATE TRIGGER hand_hygiene_audits_guard BEFORE UPDATE OR DELETE ON hand_hygiene_audits FOR EACH ROW EXECUTE FUNCTION append_only_guard();

CREATE TABLE waste_entries (
    id                 uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id        uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    waste_date         date        NOT NULL,
    category           text        NOT NULL CHECK (category IN ('infectious', 'sharps', 'pathological', 'pharmaceutical', 'chemical')),
    kg                 numeric(7, 2) NOT NULL CHECK (kg > 0 AND kg <= 500),
    stored_at          text        NOT NULL,
    recorded_by        uuid REFERENCES users (id) ON DELETE SET NULL,
    recorded_at        timestamptz NOT NULL DEFAULT now(),
    handover_date      date,
    handover_transporter text,
    handover_manifest  text,
    handover_by        uuid REFERENCES users (id) ON DELETE SET NULL,
    CHECK ((handover_date IS NULL) = (handover_manifest IS NULL) AND (handover_date IS NULL) = (handover_transporter IS NULL))
);
CREATE INDEX waste_entries_register ON waste_entries (facility_id, waste_date DESC, id DESC);

CREATE FUNCTION waste_entries_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'waste entries cannot be deleted';
    END IF;
    IF OLD.handover_date IS NOT NULL THEN
        RAISE EXCEPTION 'a handed-over waste entry cannot change';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR NEW.facility_id IS DISTINCT FROM OLD.facility_id OR NEW.waste_date IS DISTINCT FROM OLD.waste_date
        OR NEW.category IS DISTINCT FROM OLD.category OR NEW.kg IS DISTINCT FROM OLD.kg OR NEW.stored_at IS DISTINCT FROM OLD.stored_at
        OR NEW.recorded_by IS DISTINCT FROM OLD.recorded_by OR NEW.recorded_at IS DISTINCT FROM OLD.recorded_at THEN
        RAISE EXCEPTION 'a waste entry is not edited; only the hand-over is added';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER waste_entries_guard BEFORE UPDATE OR DELETE ON waste_entries FOR EACH ROW EXECUTE FUNCTION waste_entries_guard();
