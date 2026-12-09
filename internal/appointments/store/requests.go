package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sangmul/medikmu-backend/internal/appointments/domain"
)

const requestCols = `
	SELECT r.id::text, r.facility_id::text, COALESCE(r.requested_by_user_id::text, ''), COALESCE(r.family_member_id::text, ''),
	       r.requested_patient, COALESCE(r.doctor_user_id::text, ''), COALESCE(du.full_name, ''), r.preferred_starts_at,
	       r.visit_type, r.reason, r.why_request, r.contact_phone, r.status, COALESCE(r.decline_reason, ''),
	       COALESCE(r.resolved_by::text, ''), r.resolved_at, COALESCE(r.appointment_id::text, ''), r.created_at`

const requestFrom = `
	FROM appointment_requests r
	LEFT JOIN users du ON du.id = r.doctor_user_id`

func scanRequest(row pgx.Row) (domain.Request, error) {
	var r domain.Request
	var snapshot []byte
	var doctorID, doctorName string
	err := row.Scan(&r.ID, &r.FacilityID, &r.RequestedByUserID, &r.FamilyMemberID, &snapshot, &doctorID, &doctorName,
		&r.PreferredStartsAt, &r.VisitType, &r.Reason, &r.WhyRequest, &r.ContactPhone, &r.Status, &r.DeclineReason,
		&r.ResolvedBy, &r.ResolvedAt, &r.AppointmentID, &r.CreatedAt)
	if err != nil {
		return domain.Request{}, err
	}
	if err := json.Unmarshal(snapshot, &r.Patient); err != nil {
		return domain.Request{}, fmt.Errorf("decode requested patient: %w", err)
	}
	if doctorID != "" {
		r.Doctor = &domain.Person{ID: doctorID, FullName: doctorName}
	}
	return r, nil
}

func (s *Postgres) CreateRequest(ctx context.Context, r domain.Request) (domain.Request, error) {
	doctorID := ""
	if r.Doctor != nil {
		doctorID = r.Doctor.ID
		if !uuidRe.MatchString(doctorID) {
			return domain.Request{}, domain.ErrDoctorNotFound
		}
	}
	snapshot, err := json.Marshal(r.Patient)
	if err != nil {
		return domain.Request{}, fmt.Errorf("encode requested patient: %w", err)
	}
	var id string
	err = s.pool.QueryRow(ctx, `
		INSERT INTO appointment_requests (facility_id, requested_by_user_id, family_member_id, requested_patient, doctor_user_id,
			preferred_starts_at, visit_type, reason, why_request, contact_phone)
		SELECT $1, $2, $3, $4::jsonb, $5, $6, $7, $8, $9, $10
		WHERE $5::uuid IS NULL OR EXISTS (SELECT 1 FROM memberships WHERE facility_id = $1 AND role = 'doctor' AND user_id = $5)
		RETURNING id::text`,
		r.FacilityID, nullable(r.RequestedByUserID), nullable(r.FamilyMemberID), snapshot, nullable(doctorID),
		r.PreferredStartsAt, r.VisitType, r.Reason, r.WhyRequest, r.ContactPhone).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Request{}, domain.ErrDoctorNotFound
	}
	if err != nil {
		return domain.Request{}, fmt.Errorf("insert appointment request: %w", err)
	}
	return s.GetRequest(ctx, r.FacilityID, id)
}

func (s *Postgres) GetRequest(ctx context.Context, facilityID, id string) (domain.Request, error) {
	if !uuidRe.MatchString(id) {
		return domain.Request{}, domain.ErrNotFound
	}
	r, err := scanRequest(s.pool.QueryRow(ctx, requestCols+requestFrom+` WHERE r.facility_id = $1 AND r.id = $2`, facilityID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Request{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Request{}, fmt.Errorf("get appointment request: %w", err)
	}
	return r, nil
}

func (s *Postgres) ListRequests(ctx context.Context, facilityID string, f domain.RequestFilter) ([]domain.Request, error) {
	var cursorAt *time.Time
	var cursorID *string
	if f.Cursor != nil {
		cursorAt, cursorID = &f.Cursor.CreatedAt, &f.Cursor.ID
	}
	rows, err := s.pool.Query(ctx, requestCols+requestFrom+`
		WHERE r.facility_id = $1
		  AND ($2 = '' OR r.status = $2)
		  AND ($3::uuid IS NULL OR r.doctor_user_id IS NULL OR r.doctor_user_id = $3::uuid)
		  AND ($4::timestamptz IS NULL OR (r.created_at, r.id) > ($4::timestamptz, $5::uuid))
		ORDER BY r.created_at, r.id
		LIMIT $6`, facilityID, f.Status, nullable(f.DoctorID), cursorAt, cursorID, f.Limit+1)
	if err != nil {
		return nil, fmt.Errorf("list appointment requests: %w", err)
	}
	defer rows.Close()
	return collectRequests(rows)
}

func collectRequests(rows pgx.Rows) ([]domain.Request, error) {
	out := []domain.Request{}
	for rows.Next() {
		r, err := scanRequest(rows)
		if err != nil {
			return nil, fmt.Errorf("scan appointment request: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Postgres) PendingRequestTotal(ctx context.Context, facilityID string) (int, error) {
	var n int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM appointment_requests WHERE facility_id = $1 AND status = 'pending'`,
		facilityID).Scan(&n); err != nil {
		return 0, fmt.Errorf("count pending appointment requests: %w", err)
	}
	return n, nil
}

// ApproveRequest runs the guarded status change and the appointment insert in one transaction. The guarded UPDATE
// takes the row lock first, so a second approval of the same request waits for the first to finish and then finds the
// request resolved. A failed insert (slot taken, unknown patient, ...) rolls the status change back.
//
// Everything that needs the pool (telling why nothing matched, mapping the insert error, reloading) happens after the
// transaction has ended: a transaction holds one connection, and asking the pool for a second one meanwhile deadlocks
// a small pool under concurrency.
func (s *Postgres) ApproveRequest(ctx context.Context, facilityID, id string, ap domain.Approval) (domain.Request, domain.Appointment, error) {
	if !uuidRe.MatchString(id) {
		return domain.Request{}, domain.Appointment{}, domain.ErrNotFound
	}
	a := ap.Appointment
	if err := validateIDs(a); err != nil {
		return domain.Request{}, domain.Appointment{}, err
	}
	apptID, resolved, err := s.approveTx(ctx, facilityID, id, ap)
	if err != nil {
		return domain.Request{}, domain.Appointment{}, err
	}
	if !resolved {
		return domain.Request{}, domain.Appointment{}, s.whyNotPending(ctx, facilityID, id)
	}
	req, err := s.GetRequest(ctx, facilityID, id)
	if err != nil {
		return domain.Request{}, domain.Appointment{}, err
	}
	appt, err := s.Get(ctx, facilityID, apptID)
	if err != nil {
		return domain.Request{}, domain.Appointment{}, err
	}
	return req, appt, nil
}

// approveTx reports whether the request was pending (and so is now approved with its appointment). It only uses tx
// while the transaction is open; on a failed insert it ends the transaction before mapping the error with the pool.
func (s *Postgres) approveTx(ctx context.Context, facilityID, id string, ap domain.Approval) (apptID string, resolved bool, err error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", false, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var got string
	err = tx.QueryRow(ctx, `
		UPDATE appointment_requests SET status = 'approved', resolved_by = $3, resolved_at = $4
		WHERE facility_id = $1 AND id = $2 AND status = 'pending'
		RETURNING id::text`, facilityID, id, nullable(ap.ActorID), ap.At).Scan(&got)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("approve appointment request: %w", err)
	}
	apptID, err = insertAppointment(ctx, tx, ap.Appointment, ap.ActorID)
	if err != nil {
		_ = tx.Rollback(ctx)
		return "", false, s.mapInsertErr(ctx, err, ap.Appointment)
	}
	if _, err := tx.Exec(ctx, `UPDATE appointment_requests SET appointment_id = $3 WHERE facility_id = $1 AND id = $2`,
		facilityID, id, apptID); err != nil {
		return "", false, fmt.Errorf("link appointment to request: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", false, fmt.Errorf("commit: %w", err)
	}
	return apptID, true, nil
}

// whyNotPending tells a missing request from a resolved one. Uses the pool: call it with no transaction open.
func (s *Postgres) whyNotPending(ctx context.Context, facilityID, id string) error {
	if _, err := s.GetRequest(ctx, facilityID, id); err != nil {
		return err
	}
	return domain.ErrRequestResolved
}

func (s *Postgres) DeclineRequest(ctx context.Context, facilityID, id, actorID, reason string, at time.Time) (domain.Request, error) {
	if !uuidRe.MatchString(id) {
		return domain.Request{}, domain.ErrNotFound
	}
	var got string
	err := s.pool.QueryRow(ctx, `
		UPDATE appointment_requests SET status = 'declined', decline_reason = $3, resolved_by = $4, resolved_at = $5
		WHERE facility_id = $1 AND id = $2 AND status = 'pending'
		RETURNING id::text`, facilityID, id, nullable(reason), nullable(actorID), at).Scan(&got)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Request{}, s.whyNotPending(ctx, facilityID, id)
	}
	if err != nil {
		return domain.Request{}, fmt.Errorf("decline appointment request: %w", err)
	}
	return s.GetRequest(ctx, facilityID, id)
}

func (s *Postgres) ExpireRequests(ctx context.Context, now, cutoff time.Time) ([]domain.Request, error) {
	rows, err := s.pool.Query(ctx, `
		WITH r AS (
			UPDATE appointment_requests SET status = 'expired', resolved_at = $1
			WHERE status = 'pending' AND (preferred_starts_at < $1 OR created_at < $2)
			RETURNING *
		)`+requestCols+`
		FROM r
		LEFT JOIN users du ON du.id = r.doctor_user_id
		ORDER BY r.created_at, r.id`, now, cutoff)
	if err != nil {
		return nil, fmt.Errorf("expire appointment requests: %w", err)
	}
	defer rows.Close()
	return collectRequests(rows)
}
