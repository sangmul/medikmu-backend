package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sangmul/medikmu-backend/internal/appointments/domain"
)

var _ domain.BookingStore = (*Postgres)(nil)

// activeStatuses are the statuses of a visit that is still ahead or under way.
const activeStatuses = `('booked', 'waiting', 'in_room', 'at_lab', 'back_from_lab')`

// BookerGet returns an appointment booked by the user. Another account's booking is not found. A malformed id is not found.
func (s *Postgres) BookerGet(ctx context.Context, userID, id string) (domain.Appointment, error) {
	a, err := scan(s.pool.QueryRow(ctx, selectCols+` WHERE a.booked_by_user_id::text = $1 AND a.id::text = $2 AND a.kind <> 'open'`,
		strings.ToLower(userID), strings.ToLower(id)))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Appointment{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Appointment{}, fmt.Errorf("get booking: %w", err)
	}
	return a, nil
}

// BookerList pages the account's bookings: upcoming ones first (soonest first), then past ones (latest first). The
// offset pages are stable because an account has few bookings.
func (s *Postgres) BookerList(ctx context.Context, userID string, f domain.BookerFilter) ([]domain.Appointment, error) {
	upcoming := `(a.status IN ` + activeStatuses + ` AND a.ends_at >= $4)`
	rows, err := s.pool.Query(ctx, selectCols+` WHERE a.booked_by_user_id::text = $1 AND a.kind <> 'open'
		AND ($2 = '' OR a.family_member_id::text = $2)
		AND (CASE $3 WHEN 'upcoming' THEN `+upcoming+` WHEN 'past' THEN NOT `+upcoming+` ELSE true END)
		ORDER BY NOT `+upcoming+`, CASE WHEN `+upcoming+` THEN a.starts_at END ASC, CASE WHEN NOT `+upcoming+` THEN a.starts_at END DESC, a.id
		LIMIT $5 OFFSET $6`,
		strings.ToLower(userID), strings.ToLower(f.FamilyMemberID), f.Scope, f.Now, f.Limit+1, f.Offset)
	if err != nil {
		return nil, fmt.Errorf("list bookings: %w", err)
	}
	defer rows.Close()
	var out []domain.Appointment
	for rows.Next() {
		a, err := scan(rows)
		if err != nil {
			return nil, fmt.Errorf("scan booking: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// CountBookedSince counts what the account created since the given instant, cancelled bookings included (the daily limit
// is about attempts that took a slot, not about what is still active).
func (s *Postgres) CountBookedSince(ctx context.Context, userID string, since time.Time) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `SELECT count(*) FROM appointments WHERE booked_by_user_id::text = $1 AND created_at >= $2`,
		strings.ToLower(userID), since).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count bookings: %w", err)
	}
	return n, nil
}

// DuplicateBooking reports an active booking of the same family member with the same doctor starting in [from, to).
func (s *Postgres) DuplicateBooking(ctx context.Context, userID, familyMemberID, facilityID, doctorID string, from, to time.Time) (bool, error) {
	var found bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM appointments
		WHERE booked_by_user_id::text = $1 AND family_member_id::text = $2 AND facility_id::text = $3 AND doctor_user_id::text = $4
		AND status IN `+activeStatuses+` AND starts_at >= $5 AND starts_at < $6)`,
		strings.ToLower(userID), strings.ToLower(familyMemberID), strings.ToLower(facilityID), strings.ToLower(doctorID), from, to).Scan(&found)
	if err != nil {
		return false, fmt.Errorf("check duplicate booking: %w", err)
	}
	return found, nil
}

// QueueAhead counts the doctor's checked-in visits of the day that start before `before`.
func (s *Postgres) QueueAhead(ctx context.Context, facilityID, doctorID string, dayStart, dayEnd, before time.Time) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `SELECT count(*) FROM appointments
		WHERE facility_id::text = $1 AND doctor_user_id::text = $2 AND kind <> 'open'
		AND starts_at >= $3 AND starts_at < $4 AND starts_at < $5
		AND status IN ('waiting', 'in_room', 'at_lab', 'back_from_lab')`,
		strings.ToLower(facilityID), strings.ToLower(doctorID), dayStart, dayEnd, before).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count queue: %w", err)
	}
	return n, nil
}

// LinkPatient sets the patient of an appointment of the facility that has none. The same patient again is a no-op.
func (s *Postgres) LinkPatient(ctx context.Context, facilityID, id, patientID string) error {
	if !uuidRe.MatchString(id) {
		return domain.ErrNotFound
	}
	if !uuidRe.MatchString(patientID) {
		return domain.ErrPatientNotFound
	}
	tag, err := s.pool.Exec(ctx, `UPDATE appointments a SET patient_id = $3::uuid, updated_at = now()
		WHERE a.facility_id::text = $1 AND a.id::text = $2 AND a.patient_id IS NULL
		AND EXISTS (SELECT 1 FROM patients p WHERE p.id = $3::uuid AND p.facility_id = a.facility_id AND p.archived_at IS NULL)`,
		strings.ToLower(facilityID), strings.ToLower(id), strings.ToLower(patientID))
	if err != nil {
		return fmt.Errorf("link patient: %w", err)
	}
	if tag.RowsAffected() == 1 {
		return nil
	}
	cur, err := s.Get(ctx, facilityID, id)
	switch {
	case err != nil:
		return err
	case cur.Patient != nil && strings.EqualFold(cur.Patient.ID, patientID):
		return nil
	case cur.Patient != nil:
		return domain.ErrPatientConflict
	default:
		return domain.ErrPatientNotFound
	}
}

// DoneVisits lists the completed visits of a patient of the facility, newest first.
func (s *Postgres) DoneVisits(ctx context.Context, facilityID, patientID string, from, to time.Time, limit, offset int) ([]domain.Appointment, error) {
	if !uuidRe.MatchString(patientID) {
		return []domain.Appointment{}, nil
	}
	var fromArg, toArg *time.Time
	if !from.IsZero() {
		fromArg = &from
	}
	if !to.IsZero() {
		toArg = &to
	}
	rows, err := s.pool.Query(ctx, selectCols+` WHERE a.facility_id::text = $1 AND a.patient_id::text = $2 AND a.status = 'done' AND a.kind <> 'open'
		AND ($3::timestamptz IS NULL OR a.starts_at >= $3) AND ($4::timestamptz IS NULL OR a.starts_at < $4)
		ORDER BY a.starts_at DESC, a.id LIMIT $5 OFFSET $6`, strings.ToLower(facilityID), strings.ToLower(patientID), fromArg, toArg, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("list done visits: %w", err)
	}
	defer rows.Close()
	out := []domain.Appointment{}
	for rows.Next() {
		a, err := scan(rows)
		if err != nil {
			return nil, fmt.Errorf("scan visit: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// HasVisitSince tells whether the facility has a booking or visit of the patient (by record, or by family member for a booking
// from the app not yet checked in) starting at or after since that is not cancelled; future ones count.
func (s *Postgres) HasVisitSince(ctx context.Context, facilityID, patientID, familyMemberID string, since time.Time) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM appointments WHERE facility_id::text = $1 AND kind <> 'open' AND status <> 'cancelled'
		AND starts_at >= $4 AND (patient_id::text = $2 OR ($3 <> '' AND family_member_id::text = $3)))`,
		strings.ToLower(facilityID), strings.ToLower(patientID), strings.ToLower(familyMemberID), since).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("check recent visit: %w", err)
	}
	return ok, nil
}

// HasBookingWith tells whether the account booked the member with that doctor and the booking is not cancelled.
func (s *Postgres) HasBookingWith(ctx context.Context, userID, familyMemberID, facilityID, doctorUserID string) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM appointments WHERE booked_by_user_id::text = $1 AND family_member_id::text = $2
		AND facility_id::text = $3 AND doctor_user_id::text = $4 AND kind <> 'open' AND status <> 'cancelled')`,
		strings.ToLower(userID), strings.ToLower(familyMemberID), strings.ToLower(facilityID), strings.ToLower(doctorUserID)).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("check booking with doctor: %w", err)
	}
	return ok, nil
}
