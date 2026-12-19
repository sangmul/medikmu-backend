-- Documents (Phase 4 #42): sick notes, health certificates, referral and follow-up letters. A draft is editable; issuing assigns a
-- gap-free number and a verification code and locks the letter. Facility scoped; content is medical data.
CREATE TABLE document_counters (
    facility_id uuid   NOT NULL REFERENCES facilities (id) ON DELETE CASCADE,
    type        text   NOT NULL,
    year        int    NOT NULL,
    last_seq    bigint NOT NULL DEFAULT 0,
    PRIMARY KEY (facility_id, type, year)
);

CREATE TABLE documents (
    id                  uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    facility_id         uuid        NOT NULL REFERENCES facilities (id) ON DELETE RESTRICT,
    type                text        NOT NULL CHECK (type IN ('sick_leave', 'health_cert', 'referral', 'control')),
    status              text        NOT NULL DEFAULT 'draft' CHECK (status IN ('draft', 'issued', 'void')),
    number              text,
    number_year         int,
    number_seq          bigint,
    verification_code   text,
    patient_id          uuid        NOT NULL REFERENCES patients (id) ON DELETE RESTRICT,
    patient_snapshot    jsonb       NOT NULL,
    visit_id            uuid        REFERENCES appointments (id) ON DELETE RESTRICT,
    content             jsonb       NOT NULL,
    created_by          uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_by_name     text        NOT NULL DEFAULT '',
    created_at          timestamptz NOT NULL DEFAULT now(),
    issued_by           uuid        REFERENCES users (id) ON DELETE SET NULL,
    issued_at           timestamptz,
    signed_by_name      text,
    signer_credentials  jsonb,
    voided_by           uuid        REFERENCES users (id) ON DELETE SET NULL,
    voided_at           timestamptz,
    void_reason         text,
    supersedes          uuid        REFERENCES documents (id) ON DELETE RESTRICT,
    billing             jsonb,
    appointment_id      uuid        REFERENCES appointments (id) ON DELETE SET NULL,
    CHECK ((status = 'draft') = (number IS NULL)),
    CHECK ((status = 'void') = (voided_at IS NOT NULL))
);
CREATE UNIQUE INDEX documents_number_uidx ON documents (facility_id, number) WHERE number IS NOT NULL;
CREATE UNIQUE INDEX documents_seq_uidx ON documents (facility_id, type, number_year, number_seq) WHERE number IS NOT NULL;
-- Public verification has no facility context, so the code is unique across the platform.
CREATE UNIQUE INDEX documents_code_uidx ON documents (verification_code) WHERE verification_code IS NOT NULL;
CREATE INDEX documents_register_idx ON documents (facility_id, (COALESCE(issued_at, created_at)) DESC, id DESC);
CREATE INDEX documents_patient_idx ON documents (facility_id, patient_id);

-- An issued or void letter never changes its content, number or patient; only billing, appointment and void fields move.
CREATE FUNCTION documents_lock_issued() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.status <> 'draft' AND (
        NEW.content IS DISTINCT FROM OLD.content OR NEW.number IS DISTINCT FROM OLD.number OR NEW.patient_snapshot IS DISTINCT FROM OLD.patient_snapshot
        OR NEW.patient_id IS DISTINCT FROM OLD.patient_id OR NEW.type IS DISTINCT FROM OLD.type OR NEW.verification_code IS DISTINCT FROM OLD.verification_code) THEN
        RAISE EXCEPTION 'issued documents are immutable' USING ERRCODE = 'check_violation';
    END IF;
    IF OLD.status = 'void' AND NEW.status <> 'void' THEN
        RAISE EXCEPTION 'a void document stays void' USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER documents_lock_issued BEFORE UPDATE ON documents FOR EACH ROW EXECUTE FUNCTION documents_lock_issued();
