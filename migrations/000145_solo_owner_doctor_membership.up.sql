-- ADR 0010: the owner of a solo_doctor facility holds two memberships there, admin and doctor.
-- Migration 000004 narrowed memberships to one role per user per facility; relax it for that one case.
DROP INDEX IF EXISTS memberships_user_facility_uidx;

-- A second membership of the same user in a facility is allowed only in a solo_doctor facility and only as the
-- admin + doctor pair. Anything else raises unique_violation, which the team code already maps to "already a member".
CREATE FUNCTION memberships_one_role_check() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM memberships m WHERE m.user_id = NEW.user_id AND m.facility_id = NEW.facility_id AND m.id <> NEW.id) THEN
        IF NEW.role NOT IN ('admin', 'doctor')
           OR EXISTS (SELECT 1 FROM memberships m WHERE m.user_id = NEW.user_id AND m.facility_id = NEW.facility_id
                      AND m.id <> NEW.id AND m.role NOT IN ('admin', 'doctor'))
           OR NOT EXISTS (SELECT 1 FROM facilities f WHERE f.id = NEW.facility_id AND f.kind = 'solo_doctor') THEN
            RAISE EXCEPTION 'user already has a role in this facility' USING ERRCODE = 'unique_violation';
        END IF;
    END IF;
    RETURN NEW;
END $$;

CREATE TRIGGER memberships_one_role BEFORE INSERT OR UPDATE OF user_id, facility_id, role ON memberships
    FOR EACH ROW EXECUTE FUNCTION memberships_one_role_check();

-- The role a session acts as (NULL = the default for that facility). Only meaningful with facility_id.
ALTER TABLE refresh_tokens ADD COLUMN role text;

-- Backfill: the owner of every existing solo_doctor facility becomes its doctor too.
INSERT INTO memberships (user_id, facility_id, role, created_at)
SELECT m.user_id, m.facility_id, 'doctor', m.created_at
  FROM memberships m JOIN facilities f ON f.id = m.facility_id
 WHERE f.kind = 'solo_doctor' AND m.role = 'admin' AND f.created_by = m.user_id
ON CONFLICT (user_id, facility_id, role) DO NOTHING;
