package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sangmul/medikmu-backend/internal/accounting/domain"
)

// Locked reports whether the facility has locked the month that contains at (in the facility's time zone).
func (s *Postgres) Locked(ctx context.Context, facilityID string, at time.Time) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM month_closes m, facilities f
		WHERE f.id = $1::uuid AND m.facility_id = f.id AND m.locked_at IS NOT NULL AND m.month = to_char($2::timestamptz AT TIME ZONE f.timezone, 'YYYY-MM'))`, facilityID, at).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("month locked: %w", err)
	}
	return ok, nil
}

const monthSelect = `SELECT m.confirmed, COALESCE(m.prepared_by::text, ''), COALESCE(pu.full_name, ''), m.prepared_at,
	COALESCE(m.locked_by::text, ''), COALESCE(lu.full_name, ''), m.locked_at
	FROM month_closes m LEFT JOIN users pu ON pu.id = m.prepared_by LEFT JOIN users lu ON lu.id = m.locked_by`

type rower interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func readMonth(ctx context.Context, q rower, facilityID, month string, lock bool) (domain.MonthClose, error) {
	m := domain.MonthClose{Month: month, Confirmed: map[string]bool{}}
	var raw []byte
	sql := monthSelect + ` WHERE m.facility_id = $1::uuid AND m.month = $2`
	if lock {
		sql += ` FOR UPDATE OF m`
	}
	err := q.QueryRow(ctx, sql, facilityID, month).Scan(&raw, &m.PreparedByID, &m.PreparedBy, &m.PreparedAt, &m.LockedByID, &m.LockedBy, &m.LockedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return m, nil
	}
	if err != nil {
		return m, fmt.Errorf("month close: %w", err)
	}
	if err := json.Unmarshal(raw, &m.Confirmed); err != nil {
		return m, fmt.Errorf("month confirmations: %w", err)
	}
	if m.Confirmed == nil {
		m.Confirmed = map[string]bool{}
	}
	return m, nil
}

// MonthClose returns the close state of a month.
func (s *Postgres) MonthClose(ctx context.Context, facilityID, month string) (domain.MonthClose, error) {
	return readMonth(ctx, s.pool, facilityID, month, false)
}

// mutate runs f on the locked month row (created when missing) and returns the new state.
func (s *Postgres) mutate(ctx context.Context, facilityID, month string, f func(tx pgx.Tx, cur domain.MonthClose) error) (domain.MonthClose, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.MonthClose{}, fmt.Errorf("begin month: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `INSERT INTO month_closes (facility_id, month) VALUES ($1::uuid, $2) ON CONFLICT DO NOTHING`, facilityID, month); err != nil {
		return domain.MonthClose{}, fmt.Errorf("ensure month: %w", err)
	}
	cur, err := readMonth(ctx, tx, facilityID, month, true)
	if err != nil {
		return domain.MonthClose{}, err
	}
	if err := f(tx, cur); err != nil {
		return domain.MonthClose{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.MonthClose{}, fmt.Errorf("commit month: %w", err)
	}
	return s.MonthClose(ctx, facilityID, month)
}

// SetConfirmation ticks or unticks a manual check and clears the prepared state.
func (s *Postgres) SetConfirmation(ctx context.Context, facilityID, month, check string, on bool) (domain.MonthClose, error) {
	return s.mutate(ctx, facilityID, month, func(tx pgx.Tx, cur domain.MonthClose) error {
		if cur.LockedAt != nil {
			return domain.ErrMonthLocked
		}
		cur.Confirmed[check] = on
		raw, _ := json.Marshal(cur.Confirmed)
		if _, err := tx.Exec(ctx, `UPDATE month_closes SET confirmed = $3, prepared_by = NULL, prepared_at = NULL WHERE facility_id = $1::uuid AND month = $2`, facilityID, month, raw); err != nil {
			return fmt.Errorf("set confirmation: %w", err)
		}
		return nil
	})
}

// Prepare records who prepared the close.
func (s *Postgres) Prepare(ctx context.Context, facilityID, month, by string, at time.Time) (domain.MonthClose, error) {
	return s.mutate(ctx, facilityID, month, func(tx pgx.Tx, cur domain.MonthClose) error {
		if cur.LockedAt != nil {
			return domain.ErrMonthLocked
		}
		if _, err := tx.Exec(ctx, `UPDATE month_closes SET prepared_by = $3::uuid, prepared_at = $4 WHERE facility_id = $1::uuid AND month = $2`, facilityID, month, by, at); err != nil {
			return fmt.Errorf("prepare month: %w", err)
		}
		return nil
	})
}

// Lock locks the month when check approves the state read under the row lock.
func (s *Postgres) Lock(ctx context.Context, facilityID, month, by string, at time.Time, check func(domain.MonthClose) error) (domain.MonthClose, error) {
	return s.mutate(ctx, facilityID, month, func(tx pgx.Tx, cur domain.MonthClose) error {
		if cur.LockedAt != nil {
			return domain.ErrMonthLocked
		}
		if err := check(cur); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE month_closes SET locked_by = $3::uuid, locked_at = $4 WHERE facility_id = $1::uuid AND month = $2`, facilityID, month, by, at); err != nil {
			return fmt.Errorf("lock month: %w", err)
		}
		return nil
	})
}

// PostStock stores the entry and marks the movements posted, in one transaction.
func (s *Postgres) PostStock(ctx context.Context, facilityID, by string, ids []string, e domain.Entry) (domain.Entry, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Entry{}, fmt.Errorf("begin stock post: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	out, err := insertEntry(ctx, tx, facilityID, by, e)
	if err != nil {
		return domain.Entry{}, err
	}
	for _, id := range ids {
		tag, err := tx.Exec(ctx, `INSERT INTO posted_stock_moves (facility_id, movement_id, entry_id) VALUES ($1::uuid, $2, $3::uuid) ON CONFLICT DO NOTHING`, facilityID, id, out.ID[len("manual:"):])
		if err != nil {
			return domain.Entry{}, fmt.Errorf("mark movement posted: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return domain.Entry{}, domain.ErrAlreadyPosted
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Entry{}, fmt.Errorf("commit stock post: %w", err)
	}
	return out, nil
}

// PostedStock returns which movement ids are already posted.
func (s *Postgres) PostedStock(ctx context.Context, facilityID string, ids []string) (map[string]bool, error) {
	out := map[string]bool{}
	rows, err := s.pool.Query(ctx, `SELECT movement_id FROM posted_stock_moves WHERE facility_id = $1::uuid`, facilityID)
	if err != nil {
		return nil, fmt.Errorf("posted stock: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan posted movement: %w", err)
		}
		out[id] = true
	}
	return out, rows.Err()
}
