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
