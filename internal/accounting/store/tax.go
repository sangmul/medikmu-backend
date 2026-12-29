package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sangmul/medikmu-backend/internal/accounting/domain"
)

// TaxRules returns the saved rules of the facility.
func (s *Postgres) TaxRules(ctx context.Context, facilityID string) ([]domain.TaxRule, error) {
	rows, err := s.pool.Query(ctx, `SELECT rule_id, due_day::int, month::int, COALESCE(source, ''), registered FROM tax_rules WHERE facility_id = $1::uuid`, facilityID)
	if err != nil {
		return nil, fmt.Errorf("tax rules: %w", err)
	}
	defer rows.Close()
	var out []domain.TaxRule
	for rows.Next() {
		var r domain.TaxRule
		if err := rows.Scan(&r.ID, &r.DueDay, &r.Month, &r.Source, &r.Registered); err != nil {
			return nil, fmt.Errorf("scan tax rule: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SaveTaxRule replaces the stored row of one rule.
func (s *Postgres) SaveTaxRule(ctx context.Context, facilityID, by string, r domain.TaxRule) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO tax_rules (facility_id, rule_id, due_day, month, source, registered, updated_by, updated_at)
		VALUES ($1::uuid, $2, $3, $4, NULLIF($5, ''), $6, NULLIF($7, '')::uuid, now())
		ON CONFLICT (facility_id, rule_id) DO UPDATE SET due_day = EXCLUDED.due_day, month = EXCLUDED.month, source = EXCLUDED.source,
			registered = EXCLUDED.registered, updated_by = EXCLUDED.updated_by, updated_at = now()`,
		facilityID, r.ID, r.DueDay, r.Month, r.Source, r.Registered, by)
	if err != nil {
		return fmt.Errorf("save tax rule: %w", err)
	}
	return nil
}

// TaxIDs returns the sealed tax IDs of the users that have one.
func (s *Postgres) TaxIDs(ctx context.Context, userIDs []string) (map[string][]byte, error) {
	out := map[string][]byte{}
	if len(userIDs) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT user_id::text, sealed FROM user_tax_ids WHERE user_id = ANY($1::uuid[])`, userIDs)
	if err != nil {
		return nil, fmt.Errorf("tax ids: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var b []byte
		if err := rows.Scan(&id, &b); err != nil {
			return nil, fmt.Errorf("scan tax id: %w", err)
		}
		out[id] = b
	}
	return out, rows.Err()
}

// SetTaxID stores a user's sealed tax ID.
func (s *Postgres) SetTaxID(ctx context.Context, userID string, sealed []byte) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO user_tax_ids (user_id, sealed, updated_at) VALUES ($1::uuid, $2, now())
		ON CONFLICT (user_id) DO UPDATE SET sealed = EXCLUDED.sealed, updated_at = now()`, userID, sealed)
	if err != nil {
		return fmt.Errorf("set tax id: %w", err)
	}
	return nil
}

// DeleteTaxID removes a user's tax ID.
func (s *Postgres) DeleteTaxID(ctx context.Context, userID string) error {
	if _, err := s.pool.Exec(ctx, `DELETE FROM user_tax_ids WHERE user_id = $1::uuid`, userID); err != nil {
		return fmt.Errorf("delete tax id: %w", err)
	}
	return nil
}

// PayoutsOfMonths lists the payouts of the facility whose month is in [fromMonth, toMonth].
func (s *Postgres) PayoutsOfMonths(ctx context.Context, facilityID, fromMonth, toMonth string) ([]domain.Payout, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+payoutCols+payoutFrom+` WHERE p.facility_id = $1::uuid AND p.month >= $2 AND p.month <= $3 ORDER BY p.month, p.id`,
		facilityID, fromMonth, toMonth)
	if err != nil {
		return nil, fmt.Errorf("payouts of months: %w", err)
	}
	defer rows.Close()
	var out []domain.Payout
	for rows.Next() {
		p, err := scanPayout(rows)
		if err != nil {
			return nil, fmt.Errorf("scan payout: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// CreateSlip records the slip once.
func (s *Postgres) CreateSlip(ctx context.Context, facilityID, by, doctorID string, year int, at time.Time) (domain.TaxSlip, error) {
	var sentBy string
	err := s.pool.QueryRow(ctx, `WITH ins AS (
			INSERT INTO tax_slips (facility_id, doctor_id, year, sent_at, sent_by) VALUES ($1::uuid, $2::uuid, $3, $4, NULLIF($5, '')::uuid) RETURNING sent_by)
		SELECT COALESCE((SELECT full_name FROM users WHERE id = ins.sent_by), '') FROM ins`, facilityID, doctorID, year, at, by).Scan(&sentBy)
	if isUnique(err, "") {
		return domain.TaxSlip{}, domain.ErrSlipAlreadySent
	}
	if err != nil {
		return domain.TaxSlip{}, fmt.Errorf("create slip: %w", err)
	}
	return domain.TaxSlip{DoctorID: doctorID, Year: year, SentAt: at, SentBy: sentBy}, nil
}

// SlipsOfYear returns the slips sent for a year, by doctor.
func (s *Postgres) SlipsOfYear(ctx context.Context, facilityID string, year int) (map[string]domain.TaxSlip, error) {
	rows, err := s.pool.Query(ctx, `SELECT t.doctor_id::text, t.sent_at, COALESCE(u.full_name, '') FROM tax_slips t LEFT JOIN users u ON u.id = t.sent_by
		WHERE t.facility_id = $1::uuid AND t.year = $2`, facilityID, year)
	if err != nil {
		return nil, fmt.Errorf("slips: %w", err)
	}
	defer rows.Close()
	out := map[string]domain.TaxSlip{}
	for rows.Next() {
		t := domain.TaxSlip{Year: year}
		if err := rows.Scan(&t.DoctorID, &t.SentAt, &t.SentBy); err != nil {
			return nil, fmt.Errorf("scan slip: %w", err)
		}
		out[t.DoctorID] = t
	}
	return out, rows.Err()
}

const taxPaymentCols = `t.id::text, t.month, t.amount, t.paid_at, COALESCE(t.paid_by::text, ''), COALESCE(u.full_name, ''), t.reference`
const taxPaymentFrom = ` FROM tax_payments t LEFT JOIN users u ON u.id = t.paid_by`

func scanTaxPayment(row pgx.Row) (domain.TaxPayment, error) {
	var p domain.TaxPayment
	err := row.Scan(&p.ID, &p.Month, &p.Amount, &p.PaidAt, &p.PaidByID, &p.PaidBy, &p.Reference)
	return p, err
}

// CreateTaxPayment records the payment of a month once.
func (s *Postgres) CreateTaxPayment(ctx context.Context, facilityID, by string, p domain.TaxPayment) (domain.TaxPayment, error) {
	var id string
	err := s.pool.QueryRow(ctx, `INSERT INTO tax_payments (facility_id, month, amount, paid_at, paid_by, reference)
		VALUES ($1::uuid, $2, $3, $4, NULLIF($5, '')::uuid, $6) RETURNING id::text`, facilityID, p.Month, p.Amount, p.PaidAt, by, p.Reference).Scan(&id)
	if isUnique(err, "") {
		return domain.TaxPayment{}, domain.ErrTaxPaid
	}
	if err != nil {
		return domain.TaxPayment{}, fmt.Errorf("create tax payment: %w", err)
	}
	out, err := scanTaxPayment(s.pool.QueryRow(ctx, `SELECT `+taxPaymentCols+taxPaymentFrom+` WHERE t.facility_id = $1::uuid AND t.id = $2::uuid`, facilityID, id))
	if err != nil {
		return domain.TaxPayment{}, fmt.Errorf("read tax payment: %w", err)
	}
	return out, nil
}

// TaxPaymentOf returns the month's payment, nil when none.
func (s *Postgres) TaxPaymentOf(ctx context.Context, facilityID, month string) (*domain.TaxPayment, error) {
	p, err := scanTaxPayment(s.pool.QueryRow(ctx, `SELECT `+taxPaymentCols+taxPaymentFrom+` WHERE t.facility_id = $1::uuid AND t.month = $2`, facilityID, month))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("tax payment: %w", err)
	}
	return &p, nil
}

// TaxPaymentsBetween lists payments made in [from, to).
func (s *Postgres) TaxPaymentsBetween(ctx context.Context, facilityID string, from, to time.Time) ([]domain.TaxPayment, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+taxPaymentCols+taxPaymentFrom+` WHERE t.facility_id = $1::uuid AND t.paid_at >= $2 AND t.paid_at < $3 ORDER BY t.paid_at`, facilityID, from, to)
	if err != nil {
		return nil, fmt.Errorf("tax payments: %w", err)
	}
	defer rows.Close()
	var out []domain.TaxPayment
	for rows.Next() {
		p, err := scanTaxPayment(rows)
		if err != nil {
			return nil, fmt.Errorf("scan tax payment: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Filings returns the filings among keys.
func (s *Postgres) Filings(ctx context.Context, facilityID string, keys []string) (map[string]domain.TaxFiling, error) {
	out := map[string]domain.TaxFiling{}
	if len(keys) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT f.key, f.filed_at, COALESCE(f.filed_by::text, ''), COALESCE(u.full_name, ''), f.reference
		FROM tax_filings f LEFT JOIN users u ON u.id = f.filed_by WHERE f.facility_id = $1::uuid AND f.key = ANY($2)`, facilityID, keys)
	if err != nil {
		return nil, fmt.Errorf("filings: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var f domain.TaxFiling
		if err := rows.Scan(&f.Key, &f.FiledAt, &f.FiledByID, &f.FiledBy, &f.Reference); err != nil {
			return nil, fmt.Errorf("scan filing: %w", err)
		}
		out[f.Key] = f
	}
	return out, rows.Err()
}

// CreateFiling marks a return filed once.
func (s *Postgres) CreateFiling(ctx context.Context, facilityID, by string, f domain.TaxFiling) (domain.TaxFiling, error) {
	_, err := s.pool.Exec(ctx, `INSERT INTO tax_filings (facility_id, key, filed_at, filed_by, reference) VALUES ($1::uuid, $2, $3, NULLIF($4, '')::uuid, $5)`,
		facilityID, f.Key, f.FiledAt, by, f.Reference)
	if isUnique(err, "") {
		return domain.TaxFiling{}, domain.ErrAlreadyFiled
	}
	if err != nil {
		return domain.TaxFiling{}, fmt.Errorf("create filing: %w", err)
	}
	got, err := s.Filings(ctx, facilityID, []string{f.Key})
	if err != nil {
		return domain.TaxFiling{}, err
	}
	return got[f.Key], nil
}

// DeleteFiling unmarks a filing and reports whether one existed.
func (s *Postgres) DeleteFiling(ctx context.Context, facilityID, key string) (bool, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM tax_filings WHERE facility_id = $1::uuid AND key = $2`, facilityID, key)
	if err != nil {
		return false, fmt.Errorf("delete filing: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// Ticks returns which of the keys are ticked.
func (s *Postgres) Ticks(ctx context.Context, facilityID string, keys []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(keys) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT key FROM tax_ticks WHERE facility_id = $1::uuid AND key = ANY($2)`, facilityID, keys)
	if err != nil {
		return nil, fmt.Errorf("ticks: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, fmt.Errorf("scan tick: %w", err)
		}
		out[k] = true
	}
	return out, rows.Err()
}

// SetTick ticks or unticks a key.
func (s *Postgres) SetTick(ctx context.Context, facilityID, by, key string, on bool) error {
	var err error
	if on {
		_, err = s.pool.Exec(ctx, `INSERT INTO tax_ticks (facility_id, key, ticked_by) VALUES ($1::uuid, $2, NULLIF($3, '')::uuid) ON CONFLICT DO NOTHING`, facilityID, key, by)
	} else {
		_, err = s.pool.Exec(ctx, `DELETE FROM tax_ticks WHERE facility_id = $1::uuid AND key = $2`, facilityID, key)
	}
	if err != nil {
		return fmt.Errorf("set tick: %w", err)
	}
	return nil
}
