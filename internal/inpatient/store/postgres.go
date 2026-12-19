// Package store persists inpatient settings and beds. Every query filters by facility_id.
package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/inpatient/domain"
)

// Postgres implements domain.Store.
type Postgres struct{ pool *pgxpool.Pool }

var _ domain.Store = (*Postgres)(nil)

// New returns a store on pool.
func New(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

const settingsCols = `facility_id::text, inpatient_enabled, on_duty_doctor_confirmed, bed_count, major_surgery_enabled, updated_at`

func scanSettings(r pgx.Row) (domain.Settings, error) {
	var s domain.Settings
	var at time.Time
	err := r.Scan(&s.FacilityID, &s.Enabled, &s.OnDutyConfirmed, &s.BedCount, &s.MajorSurgery, &at)
	s.UpdatedAt = &at
	return s, err
}

// Settings returns the saved settings or the defaults.
func (s *Postgres) Settings(ctx context.Context, facilityID string) (domain.Settings, error) {
	out, err := scanSettings(s.pool.QueryRow(ctx, `SELECT `+settingsCols+` FROM inpatient_settings WHERE facility_id = $1::uuid`, facilityID))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Settings{FacilityID: facilityID}, nil
	}
	if err != nil {
		return domain.Settings{}, fmt.Errorf("settings: %w", err)
	}
	return out, nil
}

const bedCols = `id::text, name, ward, ordinal, status, COALESCE(reason, ''), status_since`

func scanBed(r pgx.Row) (domain.Bed, error) {
	var b domain.Bed
	err := r.Scan(&b.ID, &b.Name, &b.Ward, &b.Ordinal, &b.Status, &b.Reason, &b.StatusSince)
	return b, err
}

func collectBeds(rows pgx.Rows) ([]domain.Bed, error) {
	defer rows.Close()
	out := []domain.Bed{}
	for rows.Next() {
		b, err := scanBed(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// Save writes the settings and creates or removes beds in one transaction, holding row locks on the settings and the beds.
func (s *Postgres) Save(ctx context.Context, facilityID, userID string, in domain.SettingsInput) (domain.Settings, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Settings{}, fmt.Errorf("save settings: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `INSERT INTO inpatient_settings (facility_id) VALUES ($1::uuid) ON CONFLICT DO NOTHING`, facilityID); err != nil {
		return domain.Settings{}, fmt.Errorf("init settings: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM inpatient_settings WHERE facility_id = $1::uuid FOR UPDATE`, facilityID); err != nil {
		return domain.Settings{}, fmt.Errorf("lock settings: %w", err)
	}
	rows, err := tx.Query(ctx, `SELECT `+bedCols+` FROM beds WHERE facility_id = $1::uuid ORDER BY ordinal FOR UPDATE`, facilityID)
	if err != nil {
		return domain.Settings{}, fmt.Errorf("lock beds: %w", err)
	}
	current, err := collectBeds(rows)
	if err != nil {
		return domain.Settings{}, fmt.Errorf("read beds: %w", err)
	}
	plan, err := domain.PlanResize(current, in.BedCount)
	if err != nil {
		return domain.Settings{}, err
	}
	for _, i := range plan.Add {
		if _, err := tx.Exec(ctx, `INSERT INTO beds (facility_id, name, ward, ordinal) VALUES ($1::uuid, $2, $3, $4)`,
			facilityID, domain.BedName(i), domain.BedWard(i), i); err != nil {
			return domain.Settings{}, fmt.Errorf("add bed: %w", err)
		}
	}
	for _, i := range plan.Remove {
		if _, err := tx.Exec(ctx, `DELETE FROM beds WHERE facility_id = $1::uuid AND ordinal = $2 AND status = 'available'`, facilityID, i); err != nil {
			return domain.Settings{}, fmt.Errorf("remove bed: %w", err)
		}
	}
	out, err := scanSettings(tx.QueryRow(ctx, `UPDATE inpatient_settings SET inpatient_enabled = $2, on_duty_doctor_confirmed = $3, bed_count = $4, updated_by = NULLIF($5, '')::uuid, updated_at = now()
		WHERE facility_id = $1::uuid RETURNING `+settingsCols, facilityID, in.Enabled, in.OnDutyConfirmed, in.BedCount, userID))
	if err != nil {
		return domain.Settings{}, fmt.Errorf("update settings: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Settings{}, fmt.Errorf("commit settings: %w", err)
	}
	return out, nil
}

// Beds lists the facility's beds by name order.
func (s *Postgres) Beds(ctx context.Context, facilityID string, f domain.BedFilter) ([]domain.Bed, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+bedCols+` FROM beds WHERE facility_id = $1::uuid AND ($2 = '' OR ward = $2) AND ($3 = '' OR status = $3) ORDER BY ordinal`,
		facilityID, f.Ward, f.Status)
	if err != nil {
		return nil, fmt.Errorf("list beds: %w", err)
	}
	out, err := collectBeds(rows)
	if err != nil {
		return nil, fmt.Errorf("list beds: %w", err)
	}
	return out, nil
}

// lockBed reads one bed of the facility for update.
func lockBed(ctx context.Context, tx pgx.Tx, facilityID, id string) (domain.Bed, error) {
	b, err := scanBed(tx.QueryRow(ctx, `SELECT `+bedCols+` FROM beds WHERE id = $1::uuid AND facility_id = $2::uuid FOR UPDATE`, id, facilityID))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Bed{}, domain.ErrBedNotFound
	}
	if err != nil {
		return domain.Bed{}, fmt.Errorf("read bed: %w", err)
	}
	return b, nil
}

func (s *Postgres) transition(ctx context.Context, facilityID, id string, check func(domain.Bed) error, status, reason string) (domain.Bed, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Bed{}, fmt.Errorf("bed transition: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	b, err := lockBed(ctx, tx, facilityID, id)
	if err != nil {
		return domain.Bed{}, err
	}
	if err := check(b); err != nil {
		return domain.Bed{}, err
	}
	out, err := scanBed(tx.QueryRow(ctx, `UPDATE beds SET status = $3, reason = NULLIF($4, ''), status_since = now() WHERE id = $1::uuid AND facility_id = $2::uuid RETURNING `+bedCols,
		id, facilityID, status, reason))
	if err != nil {
		return domain.Bed{}, fmt.Errorf("update bed: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Bed{}, fmt.Errorf("commit bed: %w", err)
	}
	return out, nil
}

// MarkCleaned moves a cleaning bed to available.
func (s *Postgres) MarkCleaned(ctx context.Context, facilityID, id string) (domain.Bed, error) {
	return s.transition(ctx, facilityID, id, func(b domain.Bed) error {
		if b.Status != domain.StatusCleaning {
			return domain.ErrBedNotCleaning
		}
		return nil
	}, domain.StatusAvailable, "")
}

// SetOutOfService takes a bed out of service or brings it back.
func (s *Postgres) SetOutOfService(ctx context.Context, facilityID, id string, out bool, reason string) (domain.Bed, error) {
	check := func(b domain.Bed) error {
		if out && b.Status == domain.StatusOccupied {
			return domain.ErrBedOccupied
		}
		if !out && b.Status != domain.StatusOutOfService {
			return domain.ErrBedNotOutOfSvc
		}
		return nil
	}
	if out {
		return s.transition(ctx, facilityID, id, check, domain.StatusOutOfService, reason)
	}
	return s.transition(ctx, facilityID, id, check, domain.StatusAvailable, "")
}
