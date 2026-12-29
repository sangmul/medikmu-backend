package store

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sangmul/medikmu-backend/internal/billing/domain"
)

var _ domain.TariffStore = (*Postgres)(nil)

func scanFees(rows pgx.Rows) ([]domain.Fee, error) {
	defer rows.Close()
	var out []domain.Fee
	for rows.Next() {
		var f domain.Fee
		if err := rows.Scan(&f.ID, &f.Code, &f.Name, &f.LengthMinutes, &f.Amount); err != nil {
			return nil, fmt.Errorf("scan fee: %w", err)
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// DoctorFees returns a doctor's saved list; ok is false when they never saved one.
func (s *Postgres) DoctorFees(ctx context.Context, facilityID, userID string) (domain.DoctorFees, bool, error) {
	rows, err := s.pool.Query(ctx, `SELECT id::text, code, name, length_minutes, amount FROM doctor_consultation_fees
		WHERE facility_id = $1::uuid AND user_id::text = $2 ORDER BY position`, facilityID, userID)
	if err != nil {
		return domain.DoctorFees{}, false, fmt.Errorf("doctor fees: %w", err)
	}
	fees, err := scanFees(rows)
	if err != nil {
		return domain.DoctorFees{}, false, err
	}
	if len(fees) == 0 {
		return domain.DoctorFees{UserID: userID}, false, nil
	}
	var at time.Time
	if err := s.pool.QueryRow(ctx, `SELECT max(updated_at) FROM doctor_consultation_fees WHERE facility_id = $1::uuid AND user_id::text = $2`, facilityID, userID).Scan(&at); err != nil {
		return domain.DoctorFees{}, false, fmt.Errorf("doctor fees time: %w", err)
	}
	return domain.DoctorFees{UserID: userID, Fees: fees, UpdatedAt: &at}, true, nil
}

// AllDoctorFees returns the saved lists of the facility by user id.
func (s *Postgres) AllDoctorFees(ctx context.Context, facilityID string) (map[string]domain.DoctorFees, error) {
	rows, err := s.pool.Query(ctx, `SELECT user_id::text, id::text, code, name, length_minutes, amount, updated_at FROM doctor_consultation_fees
		WHERE facility_id = $1::uuid ORDER BY user_id, position`, facilityID)
	if err != nil {
		return nil, fmt.Errorf("all doctor fees: %w", err)
	}
	defer rows.Close()
	out := map[string]domain.DoctorFees{}
	for rows.Next() {
		var uid string
		var f domain.Fee
		var at time.Time
		if err := rows.Scan(&uid, &f.ID, &f.Code, &f.Name, &f.LengthMinutes, &f.Amount, &at); err != nil {
			return nil, fmt.Errorf("scan doctor fee: %w", err)
		}
		d := out[uid]
		d.UserID = uid
		d.Fees = append(d.Fees, f)
		if d.UpdatedAt == nil || at.After(*d.UpdatedAt) {
			t := at
			d.UpdatedAt = &t
		}
		out[uid] = d
	}
	return out, rows.Err()
}

// ReplaceDoctorFees replaces a doctor's list as one set.
func (s *Postgres) ReplaceDoctorFees(ctx context.Context, facilityID, userID string, fees []domain.Fee) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("replace fees: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `DELETE FROM doctor_consultation_fees WHERE facility_id = $1::uuid AND user_id::text = $2`, facilityID, userID); err != nil {
		return fmt.Errorf("replace fees: %w", err)
	}
	for i, f := range fees {
		if _, err := tx.Exec(ctx, `INSERT INTO doctor_consultation_fees (facility_id, user_id, code, name, length_minutes, amount, position)
			VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7)`, facilityID, userID, f.Code, f.Name, f.LengthMinutes, f.Amount, i); err != nil {
			return fmt.Errorf("insert fee: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("replace fees: %w", err)
	}
	return nil
}

func (s *Postgres) amounts(ctx context.Context, q, facilityID string) (map[string]int64, *time.Time, error) {
	rows, err := s.pool.Query(ctx, q, facilityID)
	if err != nil {
		return nil, nil, fmt.Errorf("tariffs: %w", err)
	}
	defer rows.Close()
	out := map[string]int64{}
	var latest *time.Time
	for rows.Next() {
		var k string
		var v int64
		var at time.Time
		if err := rows.Scan(&k, &v, &at); err != nil {
			return nil, nil, fmt.Errorf("scan tariff: %w", err)
		}
		out[k] = v
		if latest == nil || at.After(*latest) {
			t := at
			latest = &t
		}
	}
	return out, latest, rows.Err()
}

// LabPrices returns the clinic's price overrides by test code.
func (s *Postgres) LabPrices(ctx context.Context, facilityID string) (map[string]int64, *time.Time, error) {
	return s.amounts(ctx, `SELECT test_code, amount, updated_at FROM lab_tariffs WHERE facility_id = $1::uuid`, facilityID)
}

// DocumentFees returns the letter fees that were set.
func (s *Postgres) DocumentFees(ctx context.Context, facilityID string) (map[string]int64, *time.Time, error) {
	return s.amounts(ctx, `SELECT kind, amount, updated_at FROM document_fees WHERE facility_id = $1::uuid`, facilityID)
}

// ReplaceTariffs replaces the clinic's lab price overrides and letter fees in one transaction.
func (s *Postgres) ReplaceTariffs(ctx context.Context, facilityID string, labs []domain.LabPrice, docs map[string]int64) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("replace tariffs: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `DELETE FROM lab_tariffs WHERE facility_id = $1::uuid`, facilityID); err != nil {
		return fmt.Errorf("replace lab tariffs: %w", err)
	}
	for _, l := range labs {
		if _, err := tx.Exec(ctx, `INSERT INTO lab_tariffs (facility_id, test_code, amount) VALUES ($1::uuid, $2, $3)`, facilityID, l.Code, l.Amount); err != nil {
			return fmt.Errorf("insert lab tariff: %w", err)
		}
	}
	for k, v := range docs {
		if _, err := tx.Exec(ctx, `INSERT INTO document_fees (facility_id, kind, amount) VALUES ($1::uuid, $2, $3)
			ON CONFLICT (facility_id, kind) DO UPDATE SET amount = EXCLUDED.amount, updated_at = now()`, facilityID, k, v); err != nil {
			return fmt.Errorf("upsert document fee: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("replace tariffs: %w", err)
	}
	return nil
}

// Recap sums paid bills by the Jakarta day of paid_at (visits and collected/covered amounts by line kind) and open bills
// by bill date (payable only), per doctor. Recomputed on every call; nothing is stored.
func (s *Postgres) Recap(ctx context.Context, facilityID, from, to, doctorID string) ([]domain.RecapRow, error) {
	rows, err := s.pool.Query(ctx, `
		WITH paid AS (
			SELECT b.doctor_id, b.doctor_name, b.id,
				COALESCE(sum(l.amount) FILTER (WHERE NOT l.covered AND l.kind = 'consultation'), 0) AS consultation,
				COALESCE(sum(l.amount) FILTER (WHERE NOT l.covered AND l.kind = 'lab'), 0) AS lab,
				COALESCE(sum(l.amount) FILTER (WHERE NOT l.covered AND l.kind = 'medicine'), 0) AS medicines,
				COALESCE(sum(l.amount) FILTER (WHERE NOT l.covered AND l.kind IN ('document', 'other')), 0) AS other,
				COALESCE(sum(l.amount) FILTER (WHERE l.covered), 0) AS covered
			FROM bills b
			JOIN bill_payments p ON p.bill_id = b.id
			LEFT JOIN bill_lines l ON l.bill_id = b.id
			WHERE b.facility_id = $1::uuid AND b.status = 'paid'
			  AND (p.paid_at AT TIME ZONE 'Asia/Jakarta')::date BETWEEN $2::date AND $3::date
			  AND ($4 = '' OR b.doctor_id::text = $4)
			GROUP BY b.doctor_id, b.doctor_name, b.id
		), open_bills AS (
			SELECT b.doctor_id, b.doctor_name, COALESCE(sum(l.amount) FILTER (WHERE NOT l.covered), 0) AS payable
			FROM bills b LEFT JOIN bill_lines l ON l.bill_id = b.id
			WHERE b.facility_id = $1::uuid AND b.status = 'open' AND b.bill_date BETWEEN $2::date AND $3::date
			  AND ($4 = '' OR b.doctor_id::text = $4)
			GROUP BY b.doctor_id, b.doctor_name, b.id
		), a AS (
			SELECT doctor_id, doctor_name, count(*)::int AS visits, sum(consultation) AS consultation, sum(lab) AS lab, sum(medicines) AS medicines,
				sum(other) AS other, sum(covered) AS covered, 0::numeric AS open FROM paid GROUP BY doctor_id, doctor_name
			UNION ALL
			SELECT doctor_id, doctor_name, 0, 0, 0, 0, 0, 0, sum(payable) FROM open_bills GROUP BY doctor_id, doctor_name
		)
		SELECT doctor_id::text, max(doctor_name), sum(visits)::int, sum(consultation)::bigint, sum(lab)::bigint, sum(medicines)::bigint,
			sum(other)::bigint, sum(covered)::bigint, sum(open)::bigint
		FROM a GROUP BY doctor_id`, facilityID, from, to, doctorID)
	if err != nil {
		return nil, fmt.Errorf("recap: %w", err)
	}
	defer rows.Close()
	var out []domain.RecapRow
	for rows.Next() {
		var r domain.RecapRow
		if err := rows.Scan(&r.DoctorID, &r.DoctorName, &r.Visits, &r.Consultation, &r.Lab, &r.Medicines, &r.Other, &r.Covered, &r.Open); err != nil {
			return nil, fmt.Errorf("scan recap: %w", err)
		}
		r.Collected = r.Consultation + r.Lab + r.Medicines + r.Other
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("recap: %w", err)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Collected != out[j].Collected {
			return out[i].Collected > out[j].Collected
		}
		return out[i].DoctorName < out[j].DoctorName
	})
	return out, nil
}
