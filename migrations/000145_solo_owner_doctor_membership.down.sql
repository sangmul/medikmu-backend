-- Drop the owner's doctor membership again (their doctor_profiles row is kept, hidden), then restore one role per user per facility.
DELETE FROM memberships d
 USING memberships a, facilities f
 WHERE d.role = 'doctor' AND a.role = 'admin' AND a.user_id = d.user_id AND a.facility_id = d.facility_id
   AND f.id = d.facility_id AND f.kind = 'solo_doctor';

ALTER TABLE refresh_tokens DROP COLUMN IF EXISTS role;
DROP TRIGGER IF EXISTS memberships_one_role ON memberships;
DROP FUNCTION IF EXISTS memberships_one_role_check();
CREATE UNIQUE INDEX memberships_user_facility_uidx ON memberships (user_id, facility_id);
