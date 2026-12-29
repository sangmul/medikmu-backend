// Package store is the PostgreSQL implementation of the schedule module's domain.Store.
//
// Doctors are the memberships with role 'doctor' joined to facilities (time zone) and doctor_profiles (visit length),
// the same deliberate shortcut as the doctors store. Every query filters by facility_id.
package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/schedule/domain"
	"github.com/sangmul/medikmu-backend/internal/schedule/slots"
)

// Postgres implements domain.Store on a pgx pool.
type Postgres struct{ pool *pgxpool.Pool }

var _ domain.Store = (*Postgres)(nil)

// New returns a Postgres-backed store.
func New(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

func (s *Postgres) Doctor(ctx context.Context, facilityID, userID string) (domain.Doctor, error) {
	var d domain.Doctor
	err := s.pool.QueryRow(ctx, `
		SELECT m.user_id::text, f.timezone, COALESCE(dp.slot_minutes, 30)::int, COALESCE(dp.bookable, false)
		FROM memberships m
		JOIN facilities f ON f.id = m.facility_id
		LEFT JOIN doctor_profiles dp ON dp.facility_id = m.facility_id AND dp.user_id = m.user_id
		WHERE m.facility_id = $1 AND m.role = 'doctor' AND m.user_id::text = lower($2::text)
		LIMIT 1`, facilityID, userID).Scan(&d.UserID, &d.Timezone, &d.SlotMinutes, &d.Bookable)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Doctor{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Doctor{}, fmt.Errorf("get schedule doctor: %w", err)
	}
	return d, nil
}

func (s *Postgres) Hours(ctx context.Context, facilityID, userID string) ([]slots.HourRange, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT weekday::int, (EXTRACT(EPOCH FROM start_time) / 60)::int, (EXTRACT(EPOCH FROM end_time) / 60)::int, COALESCE(room, '')
		FROM doctor_hours
		WHERE facility_id = $1 AND user_id::text = lower($2::text)
		ORDER BY weekday, start_time`, facilityID, userID)
	if err != nil {
		return nil, fmt.Errorf("list doctor hours: %w", err)
	}
	defer rows.Close()
	out := []slots.HourRange{}
	for rows.Next() {
		var h slots.HourRange
		if err := rows.Scan(&h.Weekday, &h.StartMin, &h.EndMin, &h.Room); err != nil {
			return nil, fmt.Errorf("scan doctor hours: %w", err)
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// ReplaceHours deletes and re-inserts the week in one transaction.
func (s *Postgres) ReplaceHours(ctx context.Context, facilityID, userID string, hours []slots.HourRange) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var uid string
	err = tx.QueryRow(ctx, `SELECT user_id::text FROM memberships
		WHERE facility_id = $1 AND role = 'doctor' AND user_id::text = lower($2::text) LIMIT 1 FOR SHARE`, facilityID, userID).Scan(&uid)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("lock doctor: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM doctor_hours WHERE facility_id = $1 AND user_id = $2::uuid`, facilityID, uid); err != nil {
		return fmt.Errorf("clear doctor hours: %w", err)
	}
	for _, h := range hours {
		var room *string
		if h.Room != "" {
			room = &h.Room
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO doctor_hours (facility_id, user_id, weekday, start_time, end_time, room)
			VALUES ($1, $2::uuid, $3, time '00:00' + $4::int * interval '1 minute', time '00:00' + $5::int * interval '1 minute', $6)`,
			facilityID, uid, h.Weekday, h.StartMin, h.EndMin, room); err != nil {
			return fmt.Errorf("insert doctor hours: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

const leaveCols = `id::text, facility_id::text, user_id::text, to_char(from_date, 'YYYY-MM-DD'), to_char(to_date, 'YYYY-MM-DD'),
	type, note, COALESCE(created_by::text, ''), created_at`

func scanLeave(row pgx.Row) (domain.Leave, error) {
	var l domain.Leave
	err := row.Scan(&l.ID, &l.FacilityID, &l.DoctorID, &l.From, &l.To, &l.Type, &l.Note, &l.CreatedBy, &l.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Leave{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Leave{}, fmt.Errorf("scan leave: %w", err)
	}
	return l, nil
}

func (s *Postgres) ListLeaves(ctx context.Context, facilityID, userID, from, to string) ([]domain.Leave, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+leaveCols+` FROM doctor_leaves
		WHERE facility_id = $1 AND user_id::text = lower($2::text)
		AND ($3 = '' OR to_date >= $3::date) AND ($4 = '' OR from_date <= $4::date)
		ORDER BY from_date, id`, facilityID, userID, from, to)
	if err != nil {
		return nil, fmt.Errorf("list leaves: %w", err)
	}
	defer rows.Close()
	out := []domain.Leave{}
	for rows.Next() {
		l, err := scanLeave(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// CreateLeave relies on the exclusion constraint doctor_leaves_no_overlap, so two concurrent overlapping requests
// cannot both succeed; the clashing leave is then looked up for the error details.
func (s *Postgres) CreateLeave(ctx context.Context, l domain.Leave) (domain.Leave, error) {
	saved, err := scanLeave(s.pool.QueryRow(ctx, `
		INSERT INTO doctor_leaves (facility_id, user_id, from_date, to_date, type, note, created_by, created_at)
		SELECT m.facility_id, m.user_id, $3::date, $4::date, $5, $6, $7::uuid, $8
		FROM memberships m
		WHERE m.facility_id = $1 AND m.role = 'doctor' AND m.user_id::text = lower($2::text)
		LIMIT 1
		RETURNING `+leaveCols, l.FacilityID, l.DoctorID, l.From, l.To, l.Type, l.Note, nullUUID(l.CreatedBy), l.CreatedAt))
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23P01" {
		var o domain.LeaveOverlapError
		qerr := s.pool.QueryRow(ctx, `
			SELECT to_char(from_date, 'YYYY-MM-DD'), to_char(to_date, 'YYYY-MM-DD') FROM doctor_leaves
			WHERE facility_id = $1 AND user_id::text = lower($2::text)
			AND daterange(from_date, to_date, '[]') && daterange($3::date, $4::date, '[]')
			ORDER BY from_date LIMIT 1`, l.FacilityID, l.DoctorID, l.From, l.To).Scan(&o.From, &o.To)
		if qerr != nil {
			return domain.Leave{}, fmt.Errorf("find overlapping leave: %w", qerr)
		}
		return domain.Leave{}, &o
	}
	if err != nil {
		return domain.Leave{}, fmt.Errorf("create leave: %w", err)
	}
	return saved, nil
}

func (s *Postgres) GetLeave(ctx context.Context, facilityID, id string) (domain.Leave, error) {
	return scanLeave(s.pool.QueryRow(ctx, `SELECT `+leaveCols+` FROM doctor_leaves
		WHERE facility_id = $1 AND id::text = lower($2::text)`, facilityID, id))
}

func (s *Postgres) DeleteLeave(ctx context.Context, facilityID, id string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM doctor_leaves WHERE facility_id = $1 AND id::text = lower($2::text)`, facilityID, id)
	if err != nil {
		return fmt.Errorf("delete leave: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrNotFound
	}
	return nil
}

func nullUUID(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
