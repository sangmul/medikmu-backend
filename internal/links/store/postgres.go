// Package store is the Postgres implementation of the links store.
//
// The claim lookup reads the facility's patients row (phone and NIK, to compare in the service) and the listing joins
// the facility name. These are narrow, deliberate cross-module reads of facts the link needs; no patient health data is
// read, and facility staff never see another facility's data through a link.
package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/links/domain"
)

// Postgres implements domain.Store.
type Postgres struct{ pool *pgxpool.Pool }

var _ domain.Store = (*Postgres)(nil)

// New returns a store on pool.
func New(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

const viewCols = `l.id::text, l.family_member_id::text, l.patient_id::text, l.facility_id::text, l.user_id::text, l.status, l.created_via,
	l.consent_at, l.consent_version, l.created_at, l.revoked_at, f.name, COALESCE(NULLIF(f.city, ''), f.address), f.timezone, p.mrn`

const viewFrom = ` FROM patient_links l JOIN facilities f ON f.id = l.facility_id JOIN patients p ON p.id = l.patient_id`

func scanView(row pgx.Row) (domain.View, error) {
	var v domain.View
	err := row.Scan(&v.ID, &v.FamilyMemberID, &v.PatientID, &v.FacilityID, &v.UserID, &v.Status, &v.CreatedVia,
		&v.ConsentAt, &v.ConsentVersion, &v.CreatedAt, &v.RevokedAt, &v.FacilityName, &v.FacilityAddress, &v.FacilityZone, &v.MRN)
	return v, err
}

// BeginAttempt counts the account's attempts under a per-account lock, so concurrent claims cannot slip past a limit.
func (s *Postgres) BeginAttempt(ctx context.Context, userID string, now time.Time) (int64, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 28))`, userID); err != nil {
		return 0, fmt.Errorf("lock attempts: %w", err)
	}
	var hour, day, failed int
	var oldestHour, oldestDay, oldestFailed *time.Time
	err = tx.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE at > $2::timestamptz - interval '1 hour'),
		       count(*) FILTER (WHERE at > $2::timestamptz - interval '1 day'),
		       count(*) FILTER (WHERE NOT success AND at > $2::timestamptz - $3::interval),
		       min(at) FILTER (WHERE at > $2::timestamptz - interval '1 hour'),
		       min(at) FILTER (WHERE at > $2::timestamptz - interval '1 day'),
		       min(at) FILTER (WHERE NOT success AND at > $2::timestamptz - $3::interval)
		FROM patient_link_attempts WHERE user_id::text = $1 AND at > $2::timestamptz - interval '1 day'`,
		strings.ToLower(userID), now, fmt.Sprintf("%d seconds", int(domain.LockoutWindow.Seconds()))).
		Scan(&hour, &day, &failed, &oldestHour, &oldestDay, &oldestFailed)
	if err != nil {
		return 0, fmt.Errorf("count attempts: %w", err)
	}
	wait := func(oldest *time.Time, window time.Duration) error {
		d := window
		if oldest != nil {
			d = max(oldest.Add(window).Sub(now), time.Second)
		}
		return &domain.RateLimitedError{RetryAfter: d}
	}
	switch {
	case failed >= domain.LockoutFailures:
		return 0, wait(oldestFailed, domain.LockoutWindow)
	case hour >= domain.MaxAttemptsPerHour:
		return 0, wait(oldestHour, time.Hour)
	case day >= domain.MaxAttemptsPerDay:
		return 0, wait(oldestDay, 24*time.Hour)
	}
	var id int64
	if err := tx.QueryRow(ctx, `INSERT INTO patient_link_attempts (user_id, at) VALUES ($1, $2) RETURNING id`, userID, now).Scan(&id); err != nil {
		return 0, fmt.Errorf("insert attempt: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit: %w", err)
	}
	return id, nil
}

// MarkVerified flags the attempt as a correct verification.
func (s *Postgres) MarkVerified(ctx context.Context, attemptID int64) error {
	if _, err := s.pool.Exec(ctx, `UPDATE patient_link_attempts SET success = true WHERE id = $1`, attemptID); err != nil {
		return fmt.Errorf("mark attempt: %w", err)
	}
	return nil
}

// FindCandidate looks a record up by facility, MRN and birth date.
func (s *Postgres) FindCandidate(ctx context.Context, facilityID, mrn, birthDate string) (domain.Candidate, error) {
	var c domain.Candidate
	err := s.pool.QueryRow(ctx, `
		SELECT id::text, facility_id::text, mrn, phone, COALESCE(nik, '')
		FROM patients
		WHERE facility_id::text = $1 AND upper(mrn) = upper($2) AND birth_date = $3::date AND archived_at IS NULL`,
		strings.ToLower(facilityID), mrn, birthDate).Scan(&c.PatientID, &c.FacilityID, &c.MRN, &c.Phone, &c.NIK)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Candidate{}, domain.ErrLinkNotFound
	}
	if err != nil {
		return domain.Candidate{}, fmt.Errorf("find patient: %w", err)
	}
	return c, nil
}

// CreateLink inserts an active link, consuming a clinic code in the same transaction when one is given.
func (s *Postgres) CreateLink(ctx context.Context, in domain.NewLink) (domain.View, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.View{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if in.CodeHash != nil {
		tag, err := tx.Exec(ctx, `UPDATE patient_link_codes SET used_at = $3
			WHERE patient_id = $1 AND code_hash = $2 AND used_at IS NULL AND expires_at > $3`, in.PatientID, in.CodeHash, in.ConsentAt)
		if err != nil {
			return domain.View{}, fmt.Errorf("consume code: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return domain.View{}, domain.ErrLinkNotFound
		}
	}
	var id string
	err = tx.QueryRow(ctx, `
		INSERT INTO patient_links (family_member_id, patient_id, facility_id, user_id, created_via, consent_at, consent_version)
		SELECT $1, p.id, p.facility_id, $3, $4, $5, $6 FROM patients p WHERE p.id = $2
		RETURNING id::text`, in.FamilyMemberID, in.PatientID, in.UserID, in.CreatedVia, in.ConsentAt, domain.ConsentVersion).Scan(&id)
	var pgErr *pgconn.PgError
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return domain.View{}, domain.ErrPatientNotFound
	case errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "patient_links_patient_active_uidx":
		return domain.View{}, domain.ErrPatientAlreadyLinked
	case errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "patient_links_member_facility_active_uidx":
		return domain.View{}, domain.ErrLinkExists
	case err != nil:
		return domain.View{}, fmt.Errorf("insert link: %w", err)
	}
	v, err := scanView(tx.QueryRow(ctx, `SELECT `+viewCols+viewFrom+` WHERE l.id::text = $1`, id))
	if err != nil {
		return domain.View{}, fmt.Errorf("read link: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.View{}, fmt.Errorf("commit: %w", err)
	}
	return v, nil
}

// OwnsMember reports whether the member belongs to the user. A malformed id is not owned.
func (s *Postgres) OwnsMember(ctx context.Context, userID, memberID string) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM family_members WHERE id::text = $2 AND user_id::text = $1)`,
		strings.ToLower(userID), strings.ToLower(memberID)).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("check member: %w", err)
	}
	return ok, nil
}

// Links lists the active links of a member the user owns.
func (s *Postgres) Links(ctx context.Context, userID, memberID string) ([]domain.View, error) {
	if ok, err := s.OwnsMember(ctx, userID, memberID); err != nil {
		return nil, err
	} else if !ok {
		return nil, domain.ErrFamilyMemberNotFound
	}
	rows, err := s.pool.Query(ctx, `SELECT `+viewCols+viewFrom+` WHERE l.family_member_id::text = $1 AND l.status = 'active' ORDER BY l.created_at DESC, l.id`,
		strings.ToLower(memberID))
	if err != nil {
		return nil, fmt.Errorf("list links: %w", err)
	}
	defer rows.Close()
	out := []domain.View{}
	for rows.Next() {
		v, err := scanView(rows)
		if err != nil {
			return nil, fmt.Errorf("scan link: %w", err)
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// Revoke ends an active link of a member the user owns.
func (s *Postgres) Revoke(ctx context.Context, userID, memberID, linkID string, now time.Time) (domain.View, error) {
	var id string
	err := s.pool.QueryRow(ctx, `UPDATE patient_links SET status = 'revoked', revoked_at = $4, revoked_by = $1::uuid
		WHERE id::text = $3 AND family_member_id::text = $2 AND user_id::text = $1 AND status = 'active' RETURNING id::text`,
		strings.ToLower(userID), strings.ToLower(memberID), strings.ToLower(linkID), now).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.View{}, domain.ErrLinkNotFound
	}
	if err != nil {
		return domain.View{}, fmt.Errorf("revoke link: %w", err)
	}
	return s.view(ctx, id)
}

// RevokeByPatient ends the active link of a record at a facility.
func (s *Postgres) RevokeByPatient(ctx context.Context, facilityID, patientID, byUserID string, now time.Time) (domain.View, error) {
	var id string
	err := s.pool.QueryRow(ctx, `UPDATE patient_links SET status = 'revoked', revoked_at = $4, revoked_by = $3::uuid
		WHERE facility_id::text = $1 AND patient_id::text = $2 AND status = 'active' RETURNING id::text`,
		strings.ToLower(facilityID), strings.ToLower(patientID), byUserID, now).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.View{}, domain.ErrLinkNotFound
	}
	if err != nil {
		return domain.View{}, fmt.Errorf("revoke link: %w", err)
	}
	return s.view(ctx, id)
}

func (s *Postgres) view(ctx context.Context, id string) (domain.View, error) {
	v, err := scanView(s.pool.QueryRow(ctx, `SELECT `+viewCols+viewFrom+` WHERE l.id::text = $1`, id))
	if err != nil {
		return domain.View{}, fmt.Errorf("read link: %w", err)
	}
	return v, nil
}

// ActivePatients is the access rule's query.
func (s *Postgres) ActivePatients(ctx context.Context, userID, memberID string) ([]domain.PatientRef, error) {
	if ok, err := s.OwnsMember(ctx, userID, memberID); err != nil {
		return nil, err
	} else if !ok {
		return nil, domain.ErrFamilyMemberNotFound
	}
	rows, err := s.pool.Query(ctx, `SELECT l.patient_id::text, l.facility_id::text, p.mrn
		FROM patient_links l JOIN patients p ON p.id = l.patient_id
		WHERE l.family_member_id::text = $1 AND l.user_id::text = $2 AND l.status = 'active' ORDER BY l.created_at, l.id`,
		strings.ToLower(memberID), strings.ToLower(userID))
	if err != nil {
		return nil, fmt.Errorf("active patients: %w", err)
	}
	defer rows.Close()
	out := []domain.PatientRef{}
	for rows.Next() {
		var r domain.PatientRef
		if err := rows.Scan(&r.PatientID, &r.FacilityID, &r.MRN); err != nil {
			return nil, fmt.Errorf("scan patient ref: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Linked reports whether the record has an active link.
func (s *Postgres) Linked(ctx context.Context, facilityID, patientID string) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM patient_links WHERE facility_id::text = $1 AND patient_id::text = $2 AND status = 'active')`,
		strings.ToLower(facilityID), strings.ToLower(patientID)).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("check link: %w", err)
	}
	return ok, nil
}

// AccountOf returns the account and member of the record's active link at the facility.
func (s *Postgres) AccountOf(ctx context.Context, facilityID, patientID string) (string, string, bool, error) {
	var userID, memberID string
	err := s.pool.QueryRow(ctx, `SELECT user_id::text, family_member_id::text FROM patient_links WHERE facility_id::text = $1 AND patient_id::text = $2 AND status = 'active'`,
		strings.ToLower(facilityID), strings.ToLower(patientID)).Scan(&userID, &memberID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, fmt.Errorf("find linked account: %w", err)
	}
	return userID, memberID, true, nil
}

// CreateCode stores a code hash for a record of the facility and retires the record's older unused codes.
func (s *Postgres) CreateCode(ctx context.Context, facilityID, patientID string, hash []byte, expiresAt time.Time, createdBy string, now time.Time) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `UPDATE patient_link_codes SET used_at = $3 WHERE facility_id::text = $1 AND patient_id::text = $2 AND used_at IS NULL`,
		strings.ToLower(facilityID), strings.ToLower(patientID), now); err != nil {
		return fmt.Errorf("retire codes: %w", err)
	}
	tag, err := tx.Exec(ctx, `INSERT INTO patient_link_codes (facility_id, patient_id, code_hash, expires_at, created_by)
		SELECT p.facility_id, p.id, $3, $4, $5 FROM patients p WHERE p.facility_id::text = $1 AND p.id::text = $2 AND p.archived_at IS NULL`,
		strings.ToLower(facilityID), strings.ToLower(patientID), hash, expiresAt, createdBy)
	if err != nil {
		return fmt.Errorf("insert code: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrPatientNotFound
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}
