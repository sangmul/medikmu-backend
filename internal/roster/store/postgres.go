// Package store persists the duty roster in Postgres (#69).
package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/roster/domain"
)

// Postgres implements domain.Store.
type Postgres struct{ pool *pgxpool.Pool }

var _ domain.Store = (*Postgres)(nil)

// New returns a store over pool.
func New(pool *pgxpool.Pool, _ ...any) *Postgres { return &Postgres{pool: pool} }

const shiftCols = `id::text, to_char(shift_date, 'YYYY-MM-DD'), shift, doctor_user_id::text, doctor_name, specialty, role, phone`

func scanShift(r pgx.Row) (domain.Shift, error) {
	var s domain.Shift
	err := r.Scan(&s.ID, &s.Date, &s.Shift, &s.DoctorID, &s.Doctor, &s.Specialty, &s.Role, &s.Phone)
	return s, err
}

const swapCols = `id::text, kind, requester_id::text, requester_name, COALESCE(cover_id::text, ''), cover_name, to_char(shift_date, 'YYYY-MM-DD'), COALESCE(shift, ''), reason, status, note`

func scanSwap(r pgx.Row) (domain.Swap, error) {
	var s domain.Swap
	err := r.Scan(&s.ID, &s.Kind, &s.RequestID, &s.Requester, &s.CoverID, &s.Cover, &s.Date, &s.Shift, &s.Reason, &s.Status, &s.Note)
	return s, err
}

func lock(ctx context.Context, tx pgx.Tx, facilityID string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('roster:' || $1, 0))`, facilityID)
	return err
}

func (s *Postgres) loc() *time.Location {
	l, err := time.LoadLocation("Asia/Jakarta")
	if err != nil {
		return time.FixedZone("WIB", 7*3600)
	}
	return l
}

// AddShift adds a doctor to a shift. Duty shifts are checked against the rest rule under a facility lock so two admins cannot race past it.
func (s *Postgres) AddShift(ctx context.Context, facilityID string, n domain.NewShift) (domain.Shift, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Shift{}, fmt.Errorf("add shift: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lock(ctx, tx, facilityID); err != nil {
		return domain.Shift{}, fmt.Errorf("lock roster: %w", err)
	}
	if n.Role == domain.DoctorOnDuty {
		rows, err := tx.Query(ctx, `SELECT to_char(shift_date, 'YYYY-MM-DD') || '|' || shift FROM roster_shifts
			WHERE facility_id = $1::uuid AND doctor_user_id = $2::uuid AND role = 'doctor_on_duty' AND shift_date BETWEEN $3::date - 1 AND $3::date + 1`, facilityID, n.DoctorID, n.Date)
		if err != nil {
			return domain.Shift{}, fmt.Errorf("rest rule: %w", err)
		}
		keys := map[string]bool{}
		for rows.Next() {
			var k string
			if err := rows.Scan(&k); err != nil {
				rows.Close()
				return domain.Shift{}, err
			}
			keys[k] = true
		}
		rows.Close()
		if domain.RestConflict(n.Date, n.Shift, keys, s.loc()) {
			return domain.Shift{}, domain.ErrRestRule
		}
	}
	sh, err := scanShift(tx.QueryRow(ctx, `INSERT INTO roster_shifts (facility_id, shift_date, shift, doctor_user_id, doctor_name, specialty, role, phone, created_by)
		VALUES ($1::uuid, $2::date, $3, $4::uuid, $5, $6, $7, $8, $9::uuid) RETURNING `+shiftCols, facilityID, n.Date, n.Shift, n.DoctorID, n.Doctor, n.Specialty, n.Role, n.Phone, n.CreatedBy))
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23505" {
		return domain.Shift{}, domain.ErrAlreadyOnShift
	}
	if err != nil {
		return domain.Shift{}, fmt.Errorf("insert shift: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Shift{}, fmt.Errorf("commit shift: %w", err)
	}
	return sh, nil
}

// DeleteShift removes a shift of the facility.
func (s *Postgres) DeleteShift(ctx context.Context, facilityID, id string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM roster_shifts WHERE id::text = $1 AND facility_id = $2::uuid`, id, facilityID)
	if err != nil {
		return fmt.Errorf("delete shift: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrShiftNotFound
	}
	return nil
}

// Range returns the shifts and the swap requests dated within from..to (inclusive).
func (s *Postgres) Range(ctx context.Context, facilityID, from, to string) ([]domain.Shift, []domain.Swap, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+shiftCols+` FROM roster_shifts WHERE facility_id = $1::uuid AND shift_date BETWEEN $2::date AND $3::date
		ORDER BY shift_date, CASE shift WHEN 'morning' THEN 0 WHEN 'afternoon' THEN 1 ELSE 2 END, doctor_name, id`, facilityID, from, to)
	if err != nil {
		return nil, nil, fmt.Errorf("roster shifts: %w", err)
	}
	shifts := []domain.Shift{}
	for rows.Next() {
		sh, err := scanShift(rows)
		if err != nil {
			rows.Close()
			return nil, nil, fmt.Errorf("scan shift: %w", err)
		}
		shifts = append(shifts, sh)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	srows, err := s.pool.Query(ctx, `SELECT `+swapCols+` FROM roster_swaps WHERE facility_id = $1::uuid AND shift_date BETWEEN $2::date AND $3::date ORDER BY shift_date, created_at, id`, facilityID, from, to)
	if err != nil {
		return nil, nil, fmt.Errorf("roster swaps: %w", err)
	}
	defer srows.Close()
	swaps := []domain.Swap{}
	for srows.Next() {
		sw, err := scanSwap(srows)
		if err != nil {
			return nil, nil, fmt.Errorf("scan swap: %w", err)
		}
		swaps = append(swaps, sw)
	}
	return shifts, swaps, srows.Err()
}

// DoctorsOn lists the names of the doctors with the doctor_on_duty role on a shift.
func (s *Postgres) DoctorsOn(ctx context.Context, facilityID, date, shift string) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT doctor_name FROM roster_shifts WHERE facility_id = $1::uuid AND shift_date = $2::date AND shift = $3 AND role = 'doctor_on_duty' ORDER BY doctor_name`, facilityID, date, shift)
	if err != nil {
		return nil, fmt.Errorf("doctors on duty: %w", err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// OnShift reports whether the user holds any shift on that date and shift (shift "" means any shift of the date).
func (s *Postgres) OnShift(ctx context.Context, facilityID, userID, date, shift string) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM roster_shifts WHERE facility_id = $1::uuid AND doctor_user_id = $2::uuid AND shift_date = $3::date AND ($4 = '' OR shift = $4))`,
		facilityID, userID, date, shift).Scan(&ok)
	return ok, err
}

// CreateSwap stores a request.
func (s *Postgres) CreateSwap(ctx context.Context, facilityID string, n domain.NewSwap) (domain.Swap, error) {
	sw, err := scanSwap(s.pool.QueryRow(ctx, `INSERT INTO roster_swaps (facility_id, kind, requester_id, requester_name, cover_id, cover_name, shift_date, shift, reason, status)
		VALUES ($1::uuid, $2, $3::uuid, $4, NULLIF($5, '')::uuid, $6, $7::date, NULLIF($8, ''), $9, $10) RETURNING `+swapCols,
		facilityID, n.Kind, n.RequesterID, n.Requester, n.CoverID, n.Cover, n.Date, n.Shift, n.Reason, n.Status))
	if err != nil {
		return domain.Swap{}, fmt.Errorf("create swap: %w", err)
	}
	return sw, nil
}

// Swap returns a request of the facility.
func (s *Postgres) Swap(ctx context.Context, facilityID, id string) (domain.Swap, error) {
	sw, err := scanSwap(s.pool.QueryRow(ctx, `SELECT `+swapCols+` FROM roster_swaps WHERE id::text = $1 AND facility_id = $2::uuid`, id, facilityID))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Swap{}, domain.ErrSwapNotFound
	}
	if err != nil {
		return domain.Swap{}, fmt.Errorf("get swap: %w", err)
	}
	return sw, nil
}

func lockSwap(ctx context.Context, tx pgx.Tx, facilityID, id string) (domain.Swap, error) {
	sw, err := scanSwap(tx.QueryRow(ctx, `SELECT `+swapCols+` FROM roster_swaps WHERE id::text = $1 AND facility_id = $2::uuid FOR UPDATE`, id, facilityID))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Swap{}, domain.ErrSwapNotFound
	}
	if err != nil {
		return domain.Swap{}, fmt.Errorf("lock swap: %w", err)
	}
	return sw, nil
}

// Agree is the named cover's agreement.
func (s *Postgres) Agree(ctx context.Context, facilityID, id, coverID string) (domain.Swap, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Swap{}, fmt.Errorf("agree: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	sw, err := lockSwap(ctx, tx, facilityID, id)
	if err != nil {
		return domain.Swap{}, err
	}
	if sw.CoverID != coverID {
		return domain.Swap{}, domain.ErrForbidden
	}
	if sw.Status != domain.WaitingColleague {
		return domain.Swap{}, domain.ErrBadTransition
	}
	if _, err := tx.Exec(ctx, `UPDATE roster_swaps SET status = 'waiting' WHERE id = $1::uuid`, id); err != nil {
		return domain.Swap{}, fmt.Errorf("agree swap: %w", err)
	}
	sw.Status = domain.Waiting
	if err := tx.Commit(ctx); err != nil {
		return domain.Swap{}, fmt.Errorf("commit agree: %w", err)
	}
	return sw, nil
}

// Decide approves or declines a request. Approval changes the shifts in the same transaction.
func (s *Postgres) Decide(ctx context.Context, facilityID, id string, approve bool, note, by string) (domain.Swap, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Swap{}, fmt.Errorf("decide: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lock(ctx, tx, facilityID); err != nil {
		return domain.Swap{}, fmt.Errorf("lock roster: %w", err)
	}
	sw, err := lockSwap(ctx, tx, facilityID, id)
	if err != nil {
		return domain.Swap{}, err
	}
	switch sw.Status {
	case domain.Approved, domain.Declined:
		return domain.Swap{}, domain.ErrRequestClosed
	case domain.WaitingColleague:
		if approve {
			return domain.Swap{}, domain.ErrWaitingForColleague
		}
	}
	if approve {
		if err := applySwap(ctx, tx, facilityID, sw); err != nil {
			return domain.Swap{}, err
		}
	}
	status := domain.Declined
	if approve {
		status = domain.Approved
	}
	if _, err := tx.Exec(ctx, `UPDATE roster_swaps SET status = $2, note = $3, decided_by = $4::uuid WHERE id = $1::uuid`, id, status, note, by); err != nil {
		return domain.Swap{}, fmt.Errorf("decide swap: %w", err)
	}
	sw.Status, sw.Note = status, note
	if err := tx.Commit(ctx); err != nil {
		return domain.Swap{}, fmt.Errorf("commit decide: %w", err)
	}
	return sw, nil
}

func applySwap(ctx context.Context, tx pgx.Tx, facilityID string, sw domain.Swap) error {
	if sw.Kind == domain.KindSwap {
		var shiftID string
		err := tx.QueryRow(ctx, `SELECT id::text FROM roster_shifts WHERE facility_id = $1::uuid AND shift_date = $2::date AND shift = $3 AND doctor_user_id = $4::uuid FOR UPDATE`,
			facilityID, sw.Date, sw.Shift, sw.RequestID).Scan(&shiftID)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrRequesterNotOnShift
		}
		if err != nil {
			return fmt.Errorf("find requester shift: %w", err)
		}
		var covered bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM roster_shifts WHERE facility_id = $1::uuid AND shift_date = $2::date AND shift = $3 AND doctor_user_id = $4::uuid)`,
			facilityID, sw.Date, sw.Shift, sw.CoverID).Scan(&covered); err != nil {
			return fmt.Errorf("check cover: %w", err)
		}
		if covered {
			return domain.ErrCoverAlreadyOnShift
		}
		if _, err := tx.Exec(ctx, `UPDATE roster_shifts SET doctor_user_id = $2::uuid, doctor_name = $3 WHERE id = $1::uuid`, shiftID, sw.CoverID, sw.Cover); err != nil {
			return fmt.Errorf("reassign shift: %w", err)
		}
		return nil
	}
	rows, err := tx.Query(ctx, `SELECT id::text, shift FROM roster_shifts WHERE facility_id = $1::uuid AND shift_date = $2::date AND doctor_user_id = $3::uuid FOR UPDATE`, facilityID, sw.Date, sw.RequestID)
	if err != nil {
		return fmt.Errorf("find day shifts: %w", err)
	}
	type row struct{ id, shift string }
	var mine []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.shift); err != nil {
			rows.Close()
			return err
		}
		mine = append(mine, r)
	}
	rows.Close()
	for _, r := range mine {
		covered := false
		if sw.CoverID != "" {
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM roster_shifts WHERE facility_id = $1::uuid AND shift_date = $2::date AND shift = $3 AND doctor_user_id = $4::uuid)`,
				facilityID, sw.Date, r.shift, sw.CoverID).Scan(&covered); err != nil {
				return fmt.Errorf("check cover: %w", err)
			}
		}
		if sw.CoverID == "" || covered {
			if _, err := tx.Exec(ctx, `DELETE FROM roster_shifts WHERE id = $1::uuid`, r.id); err != nil {
				return fmt.Errorf("drop shift: %w", err)
			}
			continue
		}
		if _, err := tx.Exec(ctx, `UPDATE roster_shifts SET doctor_user_id = $2::uuid, doctor_name = $3 WHERE id = $1::uuid`, r.id, sw.CoverID, sw.Cover); err != nil {
			return fmt.Errorf("reassign shift: %w", err)
		}
	}
	return nil
}
