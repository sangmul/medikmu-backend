// Package store persists the SATUSEHAT connector in Postgres. Every statement is keyed by a facility id.
package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/satusehat/domain"
)

// Postgres is the Postgres store.
type Postgres struct{ pool *pgxpool.Pool }

// New returns a Postgres store.
func New(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

var _ domain.Store = (*Postgres)(nil)

const nikOK = `p.nik ~ '^[0-9]{16}$'`

// Connection implements domain.Store.
func (s *Postgres) Connection(ctx context.Context, facilityID string) (domain.Connection, []byte, error) {
	c := domain.Connection{FacilityID: facilityID}
	var sealed []byte
	err := s.pool.QueryRow(ctx, `SELECT organization_id, client_id, client_secret_enc, enabled, enabled_since, last_check_at, last_check_ok, updated_at
		FROM satusehat_connections WHERE facility_id = $1`, facilityID).
		Scan(&c.OrganizationID, &c.ClientID, &sealed, &c.Enabled, &c.EnabledSince, &c.LastCheckAt, &c.LastCheckOK, &c.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Connection{}, nil, domain.ErrNotConnected
	}
	if err != nil {
		return domain.Connection{}, nil, fmt.Errorf("satusehat connection: %w", err)
	}
	return c, sealed, nil
}

// SaveConnection implements domain.Store. Changing the credentials clears the last check: it no longer describes them.
func (s *Postgres) SaveConnection(ctx context.Context, c domain.Connection, secretEnc []byte, actorID string) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO satusehat_connections (facility_id, organization_id, client_id, client_secret_enc, enabled, enabled_since, updated_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7::uuid)
		ON CONFLICT (facility_id) DO UPDATE SET organization_id = EXCLUDED.organization_id, client_id = EXCLUDED.client_id,
			client_secret_enc = EXCLUDED.client_secret_enc, enabled = EXCLUDED.enabled, enabled_since = EXCLUDED.enabled_since,
			updated_by = EXCLUDED.updated_by, updated_at = now(),
			location_id = CASE WHEN satusehat_connections.organization_id = EXCLUDED.organization_id THEN satusehat_connections.location_id END,
			last_check_at = CASE WHEN satusehat_connections.client_id = EXCLUDED.client_id AND satusehat_connections.organization_id = EXCLUDED.organization_id
				AND satusehat_connections.client_secret_enc = EXCLUDED.client_secret_enc THEN satusehat_connections.last_check_at END,
			last_check_ok = CASE WHEN satusehat_connections.client_id = EXCLUDED.client_id AND satusehat_connections.organization_id = EXCLUDED.organization_id
				AND satusehat_connections.client_secret_enc = EXCLUDED.client_secret_enc THEN satusehat_connections.last_check_ok END`,
		c.FacilityID, c.OrganizationID, c.ClientID, secretEnc, c.Enabled, c.EnabledSince, actorID)
	if err != nil {
		return fmt.Errorf("satusehat save connection: %w", err)
	}
	return nil
}

// RecordCheck implements domain.Store.
func (s *Postgres) RecordCheck(ctx context.Context, facilityID string, ok bool, at time.Time) error {
	if _, err := s.pool.Exec(ctx, `UPDATE satusehat_connections SET last_check_at = $2, last_check_ok = $3 WHERE facility_id = $1`, facilityID, at, ok); err != nil {
		return fmt.Errorf("satusehat record check: %w", err)
	}
	return nil
}

// Enqueue implements domain.Store: visits finished after the connection was turned on, of patients with a valid NIK.
func (s *Postgres) Enqueue(ctx context.Context, facilityID string, limit int) (int, error) {
	tag, err := s.pool.Exec(ctx, `INSERT INTO satusehat_outbox (facility_id, appointment_id)
		SELECT a.facility_id, a.id FROM appointments a
		JOIN satusehat_connections c ON c.facility_id = a.facility_id AND c.enabled AND c.enabled_since IS NOT NULL
		JOIN patients p ON p.id = a.patient_id AND p.facility_id = a.facility_id
		WHERE a.facility_id = $1 AND a.status = 'done' AND a.kind <> 'open' AND a.completed_at >= c.enabled_since AND `+nikOK+`
		ORDER BY a.completed_at LIMIT $2
		ON CONFLICT (facility_id, appointment_id) DO NOTHING`, facilityID, limit)
	if err != nil {
		return 0, fmt.Errorf("satusehat enqueue: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// Claim implements domain.Store.
func (s *Postgres) Claim(ctx context.Context, facilityID string, limit int, lease time.Duration) ([]domain.Job, error) {
	rows, err := s.pool.Query(ctx, `UPDATE satusehat_outbox o SET next_attempt_at = now() + $3::interval
		WHERE o.id IN (SELECT id FROM satusehat_outbox WHERE facility_id = $1 AND status = 'pending' AND next_attempt_at <= now()
			ORDER BY next_attempt_at, created_at LIMIT $2 FOR UPDATE SKIP LOCKED)
		RETURNING o.id::text, o.facility_id::text, o.appointment_id::text, o.attempts`, facilityID, limit, fmt.Sprintf("%d seconds", int(lease.Seconds())))
	if err != nil {
		return nil, fmt.Errorf("satusehat claim: %w", err)
	}
	defer rows.Close()
	var out []domain.Job
	for rows.Next() {
		var j domain.Job
		if err := rows.Scan(&j.ID, &j.FacilityID, &j.AppointmentID, &j.Attempts); err != nil {
			return nil, fmt.Errorf("satusehat claim: %w", err)
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// Visit implements domain.Store.
func (s *Postgres) Visit(ctx context.Context, facilityID, appointmentID string) (domain.Visit, error) {
	v := domain.Visit{AppointmentID: appointmentID}
	err := s.pool.QueryRow(ctx, `SELECT a.patient_id::text, COALESCE(a.doctor_user_id::text, ''), p.nik, a.starts_at, a.completed_at
		FROM appointments a JOIN patients p ON p.id = a.patient_id AND p.facility_id = a.facility_id
		WHERE a.facility_id = $1 AND a.id = $2 AND a.status = 'done' AND `+nikOK, facilityID, appointmentID).Scan(&v.PatientID, &v.DoctorID, &v.NIK, &v.Start, &v.End)
	if err != nil {
		return domain.Visit{}, fmt.Errorf("satusehat visit: %w", err)
	}
	rows, err := s.pool.Query(ctx, `SELECT d.id::text, d.code FROM diagnoses d
		WHERE d.facility_id = $1 AND d.appointment_id = $2 AND d.code IS NOT NULL AND d.removed_at IS NULL ORDER BY d.kind DESC, d.created_at, d.id`, facilityID, appointmentID)
	if err != nil {
		return domain.Visit{}, fmt.Errorf("satusehat diagnoses: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var d domain.Diagnosis
		if err := rows.Scan(&d.ID, &d.Code); err != nil {
			return domain.Visit{}, fmt.Errorf("satusehat diagnoses: %w", err)
		}
		v.Diagnoses = append(v.Diagnoses, d)
	}
	return v, rows.Err()
}

// IHS implements domain.Store: "" when the number is not cached yet.
func (s *Postgres) IHS(ctx context.Context, facilityID, patientID string) (string, error) {
	var ihs string
	err := s.pool.QueryRow(ctx, `SELECT ihs_number FROM satusehat_patients WHERE facility_id = $1 AND patient_id = $2`, facilityID, patientID).Scan(&ihs)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("satusehat ihs: %w", err)
	}
	return ihs, nil
}

// SaveIHS implements domain.Store.
func (s *Postgres) SaveIHS(ctx context.Context, facilityID, patientID, ihs string) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO satusehat_patients (facility_id, patient_id, ihs_number) VALUES ($1, $2, $3)
		ON CONFLICT (facility_id, patient_id) DO UPDATE SET ihs_number = EXCLUDED.ihs_number`, facilityID, patientID, ihs)
	if err != nil {
		return fmt.Errorf("satusehat save ihs: %w", err)
	}
	return nil
}

// MarkSent implements domain.Store.
func (s *Postgres) MarkSent(ctx context.Context, jobID, encounterIHS string) error {
	_, err := s.pool.Exec(ctx, `UPDATE satusehat_outbox SET status = 'sent', encounter_ihs = $2, sent_at = now(), last_error = NULL WHERE id = $1`, jobID, encounterIHS)
	if err != nil {
		return fmt.Errorf("satusehat mark sent: %w", err)
	}
	return nil
}

// MarkRetry implements domain.Store.
func (s *Postgres) MarkRetry(ctx context.Context, jobID, code string, after time.Duration) error {
	_, err := s.pool.Exec(ctx, `UPDATE satusehat_outbox SET attempts = attempts + 1, last_error = $2, next_attempt_at = now() + $3::interval WHERE id = $1`,
		jobID, code, fmt.Sprintf("%d seconds", int(after.Seconds())))
	if err != nil {
		return fmt.Errorf("satusehat mark retry: %w", err)
	}
	return nil
}

// MarkFailed implements domain.Store.
func (s *Postgres) MarkFailed(ctx context.Context, jobID, code string) error {
	_, err := s.pool.Exec(ctx, `UPDATE satusehat_outbox SET status = 'failed', attempts = attempts + 1, last_error = $2, next_attempt_at = now() WHERE id = $1`, jobID, code)
	if err != nil {
		return fmt.Errorf("satusehat mark failed: %w", err)
	}
	return nil
}

// QueueCounts implements domain.Store.
func (s *Postgres) QueueCounts(ctx context.Context, facilityID string) (domain.Queue, error) {
	var q domain.Queue
	err := s.pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE status = 'pending'), count(*) FILTER (WHERE status = 'sent'), count(*) FILTER (WHERE status = 'failed')
		FROM satusehat_outbox WHERE facility_id = $1`, facilityID).Scan(&q.Pending, &q.Sent, &q.Failed)
	if err != nil {
		return domain.Queue{}, fmt.Errorf("satusehat queue: %w", err)
	}
	return q, nil
}

// Failures implements domain.Store.
func (s *Postgres) Failures(ctx context.Context, facilityID string, limit int) ([]domain.Failure, error) {
	rows, err := s.pool.Query(ctx, `SELECT id::text, appointment_id::text, COALESCE(last_error, ''), attempts, next_attempt_at FROM satusehat_outbox
		WHERE facility_id = $1 AND status = 'failed' ORDER BY next_attempt_at DESC, id LIMIT $2`, facilityID, limit)
	if err != nil {
		return nil, fmt.Errorf("satusehat failures: %w", err)
	}
	defer rows.Close()
	var out []domain.Failure
	for rows.Next() {
		var f domain.Failure
		if err := rows.Scan(&f.ID, &f.AppointmentID, &f.Code, &f.Attempts, &f.At); err != nil {
			return nil, fmt.Errorf("satusehat failures: %w", err)
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// RecentSent implements domain.Store.
func (s *Postgres) RecentSent(ctx context.Context, facilityID string, limit int) ([]domain.Sent, error) {
	rows, err := s.pool.Query(ctx, `SELECT appointment_id::text, COALESCE(encounter_ihs, ''), sent_at FROM satusehat_outbox
		WHERE facility_id = $1 AND status = 'sent' AND sent_at IS NOT NULL ORDER BY sent_at DESC, id LIMIT $2`, facilityID, limit)
	if err != nil {
		return nil, fmt.Errorf("satusehat recent: %w", err)
	}
	defer rows.Close()
	var out []domain.Sent
	for rows.Next() {
		var r domain.Sent
		if err := rows.Scan(&r.AppointmentID, &r.EncounterID, &r.At); err != nil {
			return nil, fmt.Errorf("satusehat recent: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// RetryFailed implements domain.Store.
func (s *Postgres) RetryFailed(ctx context.Context, facilityID string) (int, error) {
	tag, err := s.pool.Exec(ctx, `UPDATE satusehat_outbox SET status = 'pending', attempts = 0, next_attempt_at = now() WHERE facility_id = $1 AND status = 'failed'`, facilityID)
	if err != nil {
		return 0, fmt.Errorf("satusehat retry: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// FacilitiesWithWork implements domain.Store: facilities whose connection is on.
func (s *Postgres) FacilitiesWithWork(ctx context.Context) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT facility_id::text FROM satusehat_connections WHERE enabled`)
	if err != nil {
		return nil, fmt.Errorf("satusehat facilities: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("satusehat facilities: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// Practitioners implements domain.Store: the doctors of the facility.
func (s *Postgres) Practitioners(ctx context.Context, facilityID string) ([]domain.Practitioner, error) {
	rows, err := s.pool.Query(ctx, `SELECT u.id::text, u.full_name, p.nik_enc IS NOT NULL, COALESCE(p.ihs_number, '')
		FROM memberships m JOIN users u ON u.id = m.user_id
		LEFT JOIN satusehat_practitioners p ON p.facility_id = m.facility_id AND p.user_id = m.user_id
		WHERE m.facility_id = $1 AND m.role = 'doctor' ORDER BY u.full_name, u.id`, facilityID)
	if err != nil {
		return nil, fmt.Errorf("satusehat practitioners: %w", err)
	}
	defer rows.Close()
	var out []domain.Practitioner
	for rows.Next() {
		var p domain.Practitioner
		if err := rows.Scan(&p.UserID, &p.Name, &p.HasNIK, &p.IHS); err != nil {
			return nil, fmt.Errorf("satusehat practitioners: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// SavePractitionerNIK implements domain.Store.
func (s *Postgres) SavePractitionerNIK(ctx context.Context, facilityID, userID string, nikEnc []byte) error {
	tag, err := s.pool.Exec(ctx, `INSERT INTO satusehat_practitioners (facility_id, user_id, nik_enc)
		SELECT $1::uuid, $2::uuid, $3 WHERE EXISTS (SELECT 1 FROM memberships m WHERE m.facility_id = $1::uuid AND m.user_id = $2::uuid AND m.role = 'doctor')
		ON CONFLICT (facility_id, user_id) DO UPDATE SET nik_enc = EXCLUDED.nik_enc, ihs_number = NULL, updated_at = now()`, facilityID, userID, nikEnc)
	if err != nil {
		return fmt.Errorf("satusehat save practitioner: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// PractitionerNIK implements domain.Store.
func (s *Postgres) PractitionerNIK(ctx context.Context, facilityID, userID string) ([]byte, string, error) {
	var enc []byte
	var ihs string
	err := s.pool.QueryRow(ctx, `SELECT nik_enc, COALESCE(ihs_number, '') FROM satusehat_practitioners WHERE facility_id = $1 AND user_id = $2`, facilityID, userID).Scan(&enc, &ihs)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, "", domain.ErrNotFound
	}
	if err != nil {
		return nil, "", fmt.Errorf("satusehat practitioner nik: %w", err)
	}
	return enc, ihs, nil
}

// SavePractitionerIHS implements domain.Store.
func (s *Postgres) SavePractitionerIHS(ctx context.Context, facilityID, userID, ihs string) error {
	if _, err := s.pool.Exec(ctx, `UPDATE satusehat_practitioners SET ihs_number = $3 WHERE facility_id = $1 AND user_id = $2`, facilityID, userID, ihs); err != nil {
		return fmt.Errorf("satusehat save practitioner ihs: %w", err)
	}
	return nil
}

// Location implements domain.Store.
func (s *Postgres) Location(ctx context.Context, facilityID string) (domain.Location, error) {
	var l domain.Location
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(c.location_id, ''), f.name FROM facilities f LEFT JOIN satusehat_connections c ON c.facility_id = f.id WHERE f.id = $1`, facilityID).Scan(&l.ID, &l.Name)
	if err != nil {
		return domain.Location{}, fmt.Errorf("satusehat location: %w", err)
	}
	return l, nil
}

// SaveLocationID implements domain.Store.
func (s *Postgres) SaveLocationID(ctx context.Context, facilityID, id string) error {
	if _, err := s.pool.Exec(ctx, `UPDATE satusehat_connections SET location_id = $2 WHERE facility_id = $1`, facilityID, id); err != nil {
		return fmt.Errorf("satusehat save location: %w", err)
	}
	return nil
}

// PatientIdentity implements domain.Store.
func (s *Postgres) PatientIdentity(ctx context.Context, facilityID, patientID string) (string, string, error) {
	var name, nik string
	err := s.pool.QueryRow(ctx, `SELECT full_name, COALESCE(nik, '') FROM patients WHERE facility_id = $1 AND id = $2 AND archived_at IS NULL`, facilityID, patientID).Scan(&name, &nik)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", domain.ErrNotFound
	}
	if err != nil {
		return "", "", fmt.Errorf("satusehat patient identity: %w", err)
	}
	return name, nik, nil
}

// UserName implements domain.Store.
func (s *Postgres) UserName(ctx context.Context, facilityID, userID string) (string, error) {
	var name string
	err := s.pool.QueryRow(ctx, `SELECT u.full_name FROM users u JOIN memberships m ON m.user_id = u.id WHERE m.facility_id = $1 AND u.id = $2 LIMIT 1`, facilityID, userID).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", domain.ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("satusehat user name: %w", err)
	}
	return name, nil
}

// SaveKYCSession implements domain.Store.
func (s *Postgres) SaveKYCSession(ctx context.Context, facilityID, patientID, requestedBy, ihs string, challengeEnc []byte, expires time.Time) error {
	if _, err := s.pool.Exec(ctx, `INSERT INTO satusehat_kyc_sessions (facility_id, patient_id, requested_by, ihs_number, challenge_enc, expires_at) VALUES ($1, $2, $3, $4, $5, $6)`,
		facilityID, patientID, requestedBy, ihs, challengeEnc, expires); err != nil {
		return fmt.Errorf("satusehat save kyc: %w", err)
	}
	return nil
}
