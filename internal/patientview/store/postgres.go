// Package store holds the patientview module's one table: which lab results an account opened.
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

	"github.com/sangmul/medikmu-backend/internal/patientview/domain"
)

// Postgres implements domain.Views.
type Postgres struct{ pool *pgxpool.Pool }

var _ domain.Views = (*Postgres)(nil)

// New returns a store on pool.
func New(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

// Viewed returns which of the lab results the account has opened.
func (s *Postgres) Viewed(ctx context.Context, userID string, ids []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT lab_result_id::text FROM lab_result_views WHERE user_id::text = $1 AND lab_result_id::text = ANY($2::text[])`,
		strings.ToLower(userID), ids)
	if err != nil {
		return nil, fmt.Errorf("read lab result views: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan lab result view: %w", err)
		}
		out[id] = true
	}
	return out, rows.Err()
}

// MarkViewed records the first open; later opens change nothing.
func (s *Postgres) MarkViewed(ctx context.Context, userID, id string, at time.Time) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO lab_result_views (lab_result_id, user_id, viewed_at) VALUES ($1::uuid, $2::uuid, $3) ON CONFLICT DO NOTHING`, id, userID, at)
	if err != nil {
		return fmt.Errorf("mark lab result viewed: %w", err)
	}
	return nil
}

var _ domain.Meds = (*Postgres)(nil)

// Doses returns the taken doses of one local date.
func (s *Postgres) Doses(ctx context.Context, memberID, date string) ([]domain.DoseLog, error) {
	rows, err := s.pool.Query(ctx, `SELECT item_id::text, to_char(dose_date, 'YYYY-MM-DD'), dose_time, taken_at FROM medication_dose_logs
		WHERE family_member_id::text = $1 AND dose_date = $2::date`, strings.ToLower(memberID), date)
	if err != nil {
		return nil, fmt.Errorf("read dose logs: %w", err)
	}
	defer rows.Close()
	out := []domain.DoseLog{}
	for rows.Next() {
		var d domain.DoseLog
		if err := rows.Scan(&d.ItemID, &d.Date, &d.Time, &d.TakenAt); err != nil {
			return nil, fmt.Errorf("scan dose log: %w", err)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// SetTaken records a taken dose; recording it again only moves the time.
func (s *Postgres) SetTaken(ctx context.Context, userID, memberID, prescriptionID string, d domain.DoseLog) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO medication_dose_logs (family_member_id, user_id, prescription_id, item_id, dose_date, dose_time, taken_at)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::date, $6, $7)
		ON CONFLICT (family_member_id, item_id, dose_date, dose_time) DO UPDATE SET taken_at = EXCLUDED.taken_at`,
		memberID, userID, prescriptionID, d.ItemID, d.Date, d.Time, d.TakenAt)
	if err != nil {
		return fmt.Errorf("record dose: %w", err)
	}
	return nil
}

// ClearTaken removes a taken dose (nothing to remove is fine).
func (s *Postgres) ClearTaken(ctx context.Context, memberID, itemID, date, clock string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM medication_dose_logs WHERE family_member_id = $1::uuid AND item_id = $2::uuid AND dose_date = $3::date AND dose_time = $4`,
		memberID, itemID, date, clock)
	if err != nil {
		return fmt.Errorf("clear dose: %w", err)
	}
	return nil
}

// Reminder returns the setting; without one the reminders are off, 10 minutes ahead.
func (s *Postgres) Reminder(ctx context.Context, memberID string) (domain.Reminder, error) {
	r := domain.Reminder{LeadMinutes: 10}
	err := s.pool.QueryRow(ctx, `SELECT enabled, lead_minutes FROM medication_reminders WHERE family_member_id::text = $1`, strings.ToLower(memberID)).Scan(&r.Enabled, &r.LeadMinutes)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return domain.Reminder{}, fmt.Errorf("read reminder: %w", err)
	}
	return r, nil
}

// SetReminder stores the setting.
func (s *Postgres) SetReminder(ctx context.Context, userID, memberID string, r domain.Reminder) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO medication_reminders (family_member_id, user_id, enabled, lead_minutes) VALUES ($1::uuid, $2::uuid, $3, $4)
		ON CONFLICT (family_member_id) DO UPDATE SET enabled = EXCLUDED.enabled, lead_minutes = EXCLUDED.lead_minutes, updated_at = now()`,
		memberID, userID, r.Enabled, r.LeadMinutes)
	if err != nil {
		return fmt.Errorf("store reminder: %w", err)
	}
	return nil
}

// CreateRefill stores a pending request. ErrRefillPending when the prescription already has one.
func (s *Postgres) CreateRefill(ctx context.Context, r domain.Refill) (domain.Refill, error) {
	err := s.pool.QueryRow(ctx, `INSERT INTO refill_requests (facility_id, prescription_id, patient_id, family_member_id, user_id, note, pharmacy_pickup)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6, $7) RETURNING id::text, created_at`,
		r.FacilityID, r.PrescriptionID, r.PatientID, r.MemberID, r.UserID, r.Note, r.PharmacyPickup).Scan(&r.ID, &r.CreatedAt)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return domain.Refill{}, domain.ErrRefillPending
	}
	if err != nil {
		return domain.Refill{}, fmt.Errorf("create refill request: %w", err)
	}
	return r, nil
}
