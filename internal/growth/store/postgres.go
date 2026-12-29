// Package store persists growth measurements.
package store

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/growth/domain"
)

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// Postgres implements domain.Store.
type Postgres struct{ pool *pgxpool.Pool }

var _ domain.Store = (*Postgres)(nil)

// New returns a store on pool.
func New(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

const cols = `g.id::text, g.facility_id::text, g.patient_id::text, to_char(g.measured_on, 'YYYY-MM-DD'), g.age_days,
	g.weight_kg::float8, g.length_cm::float8, g.head_cm::float8, g.lying, g.note, g.recorded_by::text, COALESCE(rb.full_name, ''), g.recorded_at,
	g.void_at, COALESCE(vb.full_name, ''), COALESCE(g.void_reason, '')`

const from = ` FROM growth_measurements g JOIN users rb ON rb.id = g.recorded_by LEFT JOIN users vb ON vb.id = g.void_by`

func scan(row pgx.Row) (domain.Measurement, error) {
	var m domain.Measurement
	var voidAt *time.Time
	var voidBy, voidReason string
	if err := row.Scan(&m.ID, &m.FacilityID, &m.PatientID, &m.Date, &m.AgeDays, &m.WeightKg, &m.LengthCm, &m.HeadCm, &m.Lying, &m.Note,
		&m.RecordedBy, &m.By, &m.RecordedAt, &voidAt, &voidBy, &voidReason); err != nil {
		return domain.Measurement{}, err
	}
	if voidAt != nil {
		m.Void = &domain.Void{At: *voidAt, By: voidBy, Reason: voidReason}
	}
	return m, nil
}

// Create inserts the measurement.
func (s *Postgres) Create(ctx context.Context, m domain.Measurement) (domain.Measurement, error) {
	var id string
	err := s.pool.QueryRow(ctx, `INSERT INTO growth_measurements (facility_id, patient_id, measured_on, age_days, weight_kg, length_cm, head_cm, lying, note, recorded_by, recorded_at)
		VALUES ($1::uuid, $2::uuid, $3::date, $4, $5, $6, $7, $8, $9, $10::uuid, $11) RETURNING id::text`,
		m.FacilityID, m.PatientID, m.Date, m.AgeDays, m.WeightKg, m.LengthCm, m.HeadCm, m.Lying, m.Note, m.RecordedBy, m.RecordedAt).Scan(&id)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return domain.Measurement{}, domain.ErrMeasurementExists
	}
	if err != nil {
		return domain.Measurement{}, fmt.Errorf("create growth measurement: %w", err)
	}
	return s.Get(ctx, m.FacilityID, id)
}

// Get returns one measurement of the facility, voided or not.
func (s *Postgres) Get(ctx context.Context, facilityID, id string) (domain.Measurement, error) {
	if !uuidRe.MatchString(facilityID) || !uuidRe.MatchString(id) {
		return domain.Measurement{}, domain.ErrMeasurementNotFound
	}
	m, err := scan(s.pool.QueryRow(ctx, `SELECT `+cols+from+` WHERE g.facility_id = $1 AND g.id = $2`, facilityID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Measurement{}, domain.ErrMeasurementNotFound
	}
	if err != nil {
		return domain.Measurement{}, fmt.Errorf("get growth measurement: %w", err)
	}
	return m, nil
}

// List returns the patient's measurements of the facility ascending by date.
func (s *Postgres) List(ctx context.Context, facilityID, patientID, fromDate, toDate string, includeVoided bool) ([]domain.Measurement, error) {
	if !uuidRe.MatchString(facilityID) || !uuidRe.MatchString(patientID) {
		return []domain.Measurement{}, nil
	}
	var f, t *string
	if fromDate != "" {
		f = &fromDate
	}
	if toDate != "" {
		t = &toDate
	}
	rows, err := s.pool.Query(ctx, `SELECT `+cols+from+` WHERE g.facility_id = $1 AND g.patient_id = $2 AND ($3 OR g.void_at IS NULL)
		AND ($4::date IS NULL OR g.measured_on >= $4::date) AND ($5::date IS NULL OR g.measured_on <= $5::date)
		ORDER BY g.measured_on, g.recorded_at LIMIT $6`, facilityID, patientID, includeVoided, f, t, domain.MaxRows)
	if err != nil {
		return nil, fmt.Errorf("list growth measurements: %w", err)
	}
	defer rows.Close()
	out := []domain.Measurement{}
	for rows.Next() {
		m, err := scan(rows)
		if err != nil {
			return nil, fmt.Errorf("scan growth measurement: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// Void marks the measurement voided.
func (s *Postgres) Void(ctx context.Context, facilityID, id, userID, reason string, at time.Time) (domain.Measurement, error) {
	if !uuidRe.MatchString(facilityID) || !uuidRe.MatchString(id) {
		return domain.Measurement{}, domain.ErrMeasurementNotFound
	}
	tag, err := s.pool.Exec(ctx, `UPDATE growth_measurements SET void_at = $3, void_by = $4::uuid, void_reason = $5 WHERE facility_id = $1 AND id = $2 AND void_at IS NULL`,
		facilityID, id, at, userID, reason)
	if err != nil {
		return domain.Measurement{}, fmt.Errorf("void growth measurement: %w", err)
	}
	m, err := s.Get(ctx, facilityID, id)
	if err != nil {
		return domain.Measurement{}, err
	}
	if tag.RowsAffected() == 0 {
		return domain.Measurement{}, domain.ErrAlreadyVoided
	}
	return m, nil
}
