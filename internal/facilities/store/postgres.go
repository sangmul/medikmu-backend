// Package store is the PostgreSQL implementation of facilities' domain.Store.
//
// Members and UserEmail read the auth-owned `users` table with a plain join. That is a deliberate shortcut
// to avoid a service round trip per member; if users ever move out of this database, replace the join
// with a call to the auth service.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/facilities/domain"
)

// Postgres implements domain.Store on a pgx pool.
type Postgres struct{ pool *pgxpool.Pool }

var _ domain.Store = (*Postgres)(nil)

// New returns a Postgres-backed store.
func New(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

const (
	pgUniqueViolation = "23505"
	pendingInviteIdx  = "invites_pending_uidx"
)

func isUnique(err error, constraint string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == pgUniqueViolation && (constraint == "" || pgErr.ConstraintName == constraint)
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

const facilityCols = `id, name, kind, phone, address, COALESCE(created_by::text, ''), created_at, updated_at,
	COALESCE(clinic_class, ''), email, city, postal_code, operating_permit_number, pic_name, pic_sip_number,
	services, specialties, facility_code, COALESCE(hospital_class, ''), COALESCE(beds, 0), departments,
	admin_contact_name, admin_contact_email, sia_number, apj_name, COALESCE(logo_file_id::text, ''), verification_status, timezone`

func scanFacility(row pgx.Row) (domain.Facility, error) {
	var f domain.Facility
	err := row.Scan(&f.ID, &f.Name, &f.Kind, &f.Phone, &f.Address, &f.CreatedBy, &f.CreatedAt, &f.UpdatedAt,
		&f.ClinicClass, &f.Email, &f.City, &f.PostalCode, &f.OperatingPermitNumber, &f.PICName, &f.PICSIPNumber,
		&f.Services, &f.Specialties, &f.FacilityCode, &f.HospitalClass, &f.Beds, &f.Departments,
		&f.AdminContactName, &f.AdminContactEmail, &f.SIANumber, &f.APJName, &f.LogoFileID, &f.VerificationStatus, &f.Timezone)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Facility{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Facility{}, fmt.Errorf("scan facility: %w", err)
	}
	return f, nil
}

func (s *Postgres) withDocuments(ctx context.Context, f domain.Facility) (domain.Facility, error) {
	rows, err := s.pool.Query(ctx, `SELECT kind, file_id FROM facility_documents WHERE facility_id = $1 ORDER BY created_at, file_id`, f.ID)
	if err != nil {
		return domain.Facility{}, fmt.Errorf("query documents: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var d domain.Document
		if err := rows.Scan(&d.Kind, &d.FileID); err != nil {
			return domain.Facility{}, fmt.Errorf("scan document: %w", err)
		}
		f.Documents = append(f.Documents, d)
	}
	return f, rows.Err()
}

func orEmpty(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

// CreateFacility inserts the facility and its first admin in one transaction. A per-user advisory lock
// serializes concurrent creates so the MaxFacilitiesPerUser cap cannot be exceeded by a race.
func (s *Postgres) CreateFacility(ctx context.Context, f domain.Facility) (domain.Facility, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Facility{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, "facility-create:"+f.CreatedBy); err != nil {
		return domain.Facility{}, fmt.Errorf("lock: %w", err)
	}
	var owned int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM facilities WHERE created_by = $1`, f.CreatedBy).Scan(&owned); err != nil {
		return domain.Facility{}, fmt.Errorf("count facilities: %w", err)
	}
	if owned >= domain.MaxFacilitiesPerUser {
		return domain.Facility{}, domain.ErrLimitReached
	}

	created, err := scanFacility(tx.QueryRow(ctx, `
		INSERT INTO facilities (name, kind, phone, address, created_by, clinic_class, email, city, postal_code,
			operating_permit_number, pic_name, pic_sip_number, services, specialties, facility_code, hospital_class, beds,
			departments, admin_contact_name, admin_contact_email, sia_number, apj_name)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22)
		RETURNING `+facilityCols,
		f.Name, f.Kind, f.Phone, f.Address, nullable(f.CreatedBy), nullable(f.ClinicClass), f.Email, f.City, f.PostalCode,
		f.OperatingPermitNumber, f.PICName, f.PICSIPNumber, orEmpty(f.Services), orEmpty(f.Specialties), f.FacilityCode,
		nullable(f.HospitalClass), nilIfZero(f.Beds, f.Kind == domain.KindHospital), orEmpty(f.Departments),
		f.AdminContactName, f.AdminContactEmail, f.SIANumber, f.APJName))
	if err != nil {
		return domain.Facility{}, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, 'admin')`,
		f.CreatedBy, created.ID); err != nil {
		return domain.Facility{}, fmt.Errorf("add creator as admin: %w", err)
	}
	if created.Kind == domain.KindSoloDoctor {
		// The owner of a solo practice is also its doctor (ADR 0010).
		if _, err := tx.Exec(ctx, `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, 'doctor')`,
			f.CreatedBy, created.ID); err != nil {
			return domain.Facility{}, fmt.Errorf("add creator as doctor: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Facility{}, fmt.Errorf("commit: %w", err)
	}
	return created, nil
}

func (s *Postgres) FacilityByID(ctx context.Context, id string) (domain.Facility, error) {
	f, err := scanFacility(s.pool.QueryRow(ctx, `SELECT `+facilityCols+` FROM facilities WHERE id = $1`, id))
	if err != nil {
		return domain.Facility{}, err
	}
	return s.withDocuments(ctx, f)
}

// UpdateFacility writes the editable profile. Hospital and pharmacy fields are not part of the web's edit form
// and stay as they are.
func (s *Postgres) UpdateFacility(ctx context.Context, f domain.Facility) (domain.Facility, error) {
	updated, err := scanFacility(s.pool.QueryRow(ctx, `
		UPDATE facilities SET name = $2, phone = $3, address = $4, email = $5, city = $6, postal_code = $7,
			operating_permit_number = $8, pic_name = $9, pic_sip_number = $10, services = $11,
			logo_file_id = $12, timezone = $13, specialties = $14, hospital_class = $15, beds = $16, updated_at = now()
		WHERE id = $1 RETURNING `+facilityCols,
		f.ID, f.Name, f.Phone, f.Address, f.Email, f.City, f.PostalCode, f.OperatingPermitNumber, f.PICName, f.PICSIPNumber,
		orEmpty(f.Services), nullable(f.LogoFileID), f.Timezone, orEmpty(f.Specialties), nullable(f.HospitalClass), nilIfZero(f.Beds, f.Kind == domain.KindHospital)))
	if err != nil {
		return domain.Facility{}, err
	}
	return s.withDocuments(ctx, updated)
}

func (s *Postgres) AddDocuments(ctx context.Context, facilityID string, docs []domain.Document) error {
	for _, d := range docs {
		if _, err := s.pool.Exec(ctx, `
			INSERT INTO facility_documents (facility_id, kind, file_id) VALUES ($1, $2, $3)
			ON CONFLICT (facility_id, file_id) DO UPDATE SET kind = EXCLUDED.kind`, facilityID, d.Kind, d.FileID); err != nil {
			return fmt.Errorf("add document: %w", err)
		}
	}
	return nil
}

func (s *Postgres) Settings(ctx context.Context, facilityID string) (domain.Settings, bool, error) {
	var (
		st  domain.Settings
		raw []byte
	)
	err := s.pool.QueryRow(ctx, `
		SELECT pharmacy_billing, pharmacist_required, accepts_prescriptions, accepted_payments, updated_at FROM facility_settings WHERE facility_id = $1`,
		facilityID).Scan(&st.PharmacyBilling, &st.PharmacistRequired, &st.AcceptsPrescriptions, &raw, &st.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Settings{}, false, nil
	}
	if err != nil {
		return domain.Settings{}, false, fmt.Errorf("query settings: %w", err)
	}
	if st.AcceptedPayments, err = decodePayments(raw); err != nil {
		return domain.Settings{}, false, err
	}
	return st, true, nil
}

func (s *Postgres) SaveSettings(ctx context.Context, facilityID, updatedBy string, st domain.Settings) (domain.Settings, error) {
	raw, err := encodePayments(st.AcceptedPayments)
	if err != nil {
		return domain.Settings{}, err
	}
	var at time.Time
	err = s.pool.QueryRow(ctx, `
		INSERT INTO facility_settings (facility_id, pharmacy_billing, pharmacist_required, accepts_prescriptions, accepted_payments, updated_by)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (facility_id) DO UPDATE SET pharmacy_billing = EXCLUDED.pharmacy_billing,
			pharmacist_required = EXCLUDED.pharmacist_required, accepts_prescriptions = EXCLUDED.accepts_prescriptions,
			accepted_payments = EXCLUDED.accepted_payments,
			updated_by = EXCLUDED.updated_by, updated_at = now()
		RETURNING updated_at`, facilityID, st.PharmacyBilling, st.PharmacistRequired, st.AcceptsPrescriptions, raw, nullable(updatedBy)).Scan(&at)
	if err != nil {
		return domain.Settings{}, fmt.Errorf("save settings: %w", err)
	}
	st.UpdatedAt = at
	return st, nil
}

func (s *Postgres) SaveCredentials(ctx context.Context, userID string, c domain.Credentials) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO practitioner_credentials (user_id, str_number, str_expiry, sip_number, sip_expiry, stra_number, sipa_number, sipa_expiry)
		VALUES ($1, $2, $3::date, $4, $5::date, $6, $7, $8::date)
		ON CONFLICT (user_id) DO UPDATE SET
			str_number  = COALESCE(NULLIF(EXCLUDED.str_number, ''), practitioner_credentials.str_number),
			str_expiry  = COALESCE(EXCLUDED.str_expiry, practitioner_credentials.str_expiry),
			sip_number  = COALESCE(NULLIF(EXCLUDED.sip_number, ''), practitioner_credentials.sip_number),
			sip_expiry  = COALESCE(EXCLUDED.sip_expiry, practitioner_credentials.sip_expiry),
			stra_number = COALESCE(NULLIF(EXCLUDED.stra_number, ''), practitioner_credentials.stra_number),
			sipa_number = COALESCE(NULLIF(EXCLUDED.sipa_number, ''), practitioner_credentials.sipa_number),
			sipa_expiry = COALESCE(EXCLUDED.sipa_expiry, practitioner_credentials.sipa_expiry),
			updated_at = now()`,
		userID, c.STRNumber, nullable(c.STRExpiry), c.SIPNumber, nullable(c.SIPExpiry), c.STRANumber, c.SIPANumber, nullable(c.SIPAExpiry))
	if err != nil {
		return fmt.Errorf("save credentials: %w", err)
	}
	return nil
}

func nilIfZero(n int, keep bool) *int {
	if !keep {
		return nil
	}
	return &n
}

func encodePayments(p domain.PaymentMethods) ([]byte, error) {
	b, err := json.Marshal(map[string]bool{"cash": p.Cash, "qris": p.QRIS, "card": p.Card, "bpjs": p.BPJS, "insurance": p.Insurance})
	if err != nil {
		return nil, fmt.Errorf("encode payments: %w", err)
	}
	return b, nil
}

func decodePayments(raw []byte) (domain.PaymentMethods, error) {
	var m map[string]bool
	if err := json.Unmarshal(raw, &m); err != nil {
		return domain.PaymentMethods{}, fmt.Errorf("decode payments: %w", err)
	}
	return domain.PaymentMethods{Cash: m["cash"], QRIS: m["qris"], Card: m["card"], BPJS: m["bpjs"], Insurance: m["insurance"]}, nil
}

func (s *Postgres) Members(ctx context.Context, facilityID string) ([]domain.Member, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT m.user_id, u.full_name, COALESCE(u.email, ''),
		       array_agg(m.role ORDER BY (m.role <> 'admin'), m.role), min(m.created_at)
		FROM memberships m JOIN users u ON u.id = m.user_id
		WHERE m.facility_id = $1
		GROUP BY m.user_id, u.full_name, u.email
		ORDER BY min(m.created_at), m.user_id`, facilityID)
	if err != nil {
		return nil, fmt.Errorf("query members: %w", err)
	}
	defer rows.Close()
	var out []domain.Member
	for rows.Next() {
		var m domain.Member
		if err := rows.Scan(&m.UserID, &m.FullName, &m.Email, &m.Roles, &m.JoinedAt); err != nil {
			return nil, fmt.Errorf("scan member: %w", err)
		}
		m.Role = m.Roles[0]
		out = append(out, m)
	}
	return out, rows.Err()
}

// RemoveMember locks the facility row so two concurrent removals cannot each see "another admin exists".
func (s *Postgres) RemoveMember(ctx context.Context, facilityID, userID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `SELECT 1 FROM facilities WHERE id = $1 FOR UPDATE`, facilityID); err != nil {
		return fmt.Errorf("lock facility: %w", err)
	}
	var rows int
	var isAdmin bool
	err = tx.QueryRow(ctx, `SELECT count(*), COALESCE(bool_or(role = 'admin'), false) FROM memberships WHERE facility_id = $1 AND user_id = $2`,
		facilityID, userID).Scan(&rows, &isAdmin)
	if err != nil {
		return fmt.Errorf("find member: %w", err)
	}
	if rows == 0 {
		return domain.ErrNotFound
	}
	if isAdmin {
		var admins int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM memberships WHERE facility_id = $1 AND role = 'admin'`, facilityID).Scan(&admins); err != nil {
			return fmt.Errorf("count admins: %w", err)
		}
		if admins <= 1 {
			return domain.ErrLastAdmin
		}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM memberships WHERE facility_id = $1 AND user_id = $2`, facilityID, userID); err != nil {
		return fmt.Errorf("delete member: %w", err)
	}
	return tx.Commit(ctx)
}

const inviteCols = `id, facility_id, email, role, token_hash, COALESCE(invited_by::text, ''), expires_at, created_at`

func scanInvite(row pgx.Row) (domain.Invite, error) {
	var i domain.Invite
	err := row.Scan(&i.ID, &i.FacilityID, &i.Email, &i.Role, &i.TokenHash, &i.InvitedBy, &i.ExpiresAt, &i.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Invite{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Invite{}, fmt.Errorf("scan invite: %w", err)
	}
	return i, nil
}

func (s *Postgres) CreateInvite(ctx context.Context, inv domain.Invite) (domain.Invite, error) {
	var member bool
	if err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM memberships m JOIN users u ON u.id = m.user_id
		               WHERE m.facility_id = $1 AND lower(u.email) = $2)`,
		inv.FacilityID, inv.Email).Scan(&member); err != nil {
		return domain.Invite{}, fmt.Errorf("check membership: %w", err)
	}
	if member {
		return domain.Invite{}, domain.ErrAlreadyMember
	}
	created, err := scanInvite(s.pool.QueryRow(ctx, `
		INSERT INTO invites (facility_id, email, role, token_hash, invited_by, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING `+inviteCols,
		inv.FacilityID, inv.Email, inv.Role, inv.TokenHash, nullable(inv.InvitedBy), inv.ExpiresAt))
	if isUnique(err, pendingInviteIdx) {
		return domain.Invite{}, domain.ErrInvitePending
	}
	return created, err
}

func (s *Postgres) PendingInvites(ctx context.Context, facilityID string, now time.Time) ([]domain.Invite, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT `+inviteCols+` FROM invites
		WHERE facility_id = $1 AND accepted_at IS NULL AND revoked_at IS NULL AND expires_at > $2
		ORDER BY created_at DESC, id DESC`, facilityID, now)
	if err != nil {
		return nil, fmt.Errorf("query invites: %w", err)
	}
	defer rows.Close()
	var out []domain.Invite
	for rows.Next() {
		inv, err := scanInvite(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, inv)
	}
	return out, rows.Err()
}

func (s *Postgres) RevokeInvite(ctx context.Context, facilityID, id string, at time.Time) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE invites SET revoked_at = $3
		WHERE id = $2 AND facility_id = $1 AND accepted_at IS NULL AND revoked_at IS NULL`, facilityID, id, at)
	if err != nil {
		return fmt.Errorf("revoke invite: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrNotFound
	}
	return nil
}

func (s *Postgres) InviteByHash(ctx context.Context, hash string) (domain.Invite, error) {
	return scanInvite(s.pool.QueryRow(ctx, `SELECT `+inviteCols+` FROM invites WHERE token_hash = $1`, hash))
}

// PendingInviteByHash returns the invite only while it can still be accepted.
func (s *Postgres) PendingInviteByHash(ctx context.Context, hash string, now time.Time) (domain.Invite, error) {
	return scanInvite(s.pool.QueryRow(ctx, `SELECT `+inviteCols+` FROM invites
		WHERE token_hash = $1 AND accepted_at IS NULL AND revoked_at IS NULL AND expires_at > $2`, hash, now))
}

// AcceptInvite consumes the invite and adds the membership in one transaction: if the user is already a
// member, the whole thing rolls back and the invite stays pending.
func (s *Postgres) AcceptInvite(ctx context.Context, inviteID, userID string, at time.Time) (domain.Invite, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Invite{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	inv, err := scanInvite(tx.QueryRow(ctx, `
		UPDATE invites SET accepted_at = $2
		WHERE id = $1 AND accepted_at IS NULL AND revoked_at IS NULL AND expires_at > $2
		RETURNING `+inviteCols, inviteID, at))
	if errors.Is(err, domain.ErrNotFound) {
		return domain.Invite{}, domain.ErrInviteInvalid
	}
	if err != nil {
		return domain.Invite{}, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, $3)`,
		userID, inv.FacilityID, inv.Role); err != nil {
		if isUnique(err, "") {
			return domain.Invite{}, domain.ErrAlreadyMember
		}
		return domain.Invite{}, fmt.Errorf("add membership: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Invite{}, fmt.Errorf("commit: %w", err)
	}
	return inv, nil
}

func (s *Postgres) UserEmail(ctx context.Context, userID string) (string, error) {
	var email string
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(email, '') FROM users WHERE id = $1`, userID).Scan(&email)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", domain.ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("query user email: %w", err)
	}
	return email, nil
}

func (s *Postgres) RotateInvite(ctx context.Context, facilityID, id, newTokenHash string, expiresAt, at time.Time) (domain.Invite, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Invite{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var accepted, revoked *time.Time
	err = tx.QueryRow(ctx, `
		SELECT accepted_at, revoked_at FROM invites WHERE id = $2 AND facility_id = $1 FOR UPDATE`,
		facilityID, id).Scan(&accepted, &revoked)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Invite{}, domain.ErrInviteNotFound
	}
	if err != nil {
		return domain.Invite{}, fmt.Errorf("lock invite: %w", err)
	}
	if accepted != nil || revoked != nil {
		return domain.Invite{}, domain.ErrInviteNotPending
	}
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM invite_resends WHERE invite_id = $1 AND created_at > $2`,
		id, at.Add(-domain.ResendWindow)).Scan(&n); err != nil {
		return domain.Invite{}, fmt.Errorf("count resends: %w", err)
	}
	if n >= domain.MaxInviteResends {
		return domain.Invite{}, domain.ErrResendLimit
	}
	if _, err := tx.Exec(ctx, `INSERT INTO invite_resends (invite_id, created_at) VALUES ($1, $2)`, id, at); err != nil {
		return domain.Invite{}, fmt.Errorf("record resend: %w", err)
	}
	inv, err := scanInvite(tx.QueryRow(ctx, `
		UPDATE invites SET token_hash = $3, expires_at = $4 WHERE id = $2 AND facility_id = $1
		RETURNING `+inviteCols, facilityID, id, newTokenHash, expiresAt))
	if err != nil {
		return domain.Invite{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Invite{}, fmt.Errorf("commit: %w", err)
	}
	return inv, nil
}
