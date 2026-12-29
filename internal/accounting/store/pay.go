package store

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sangmul/medikmu-backend/internal/accounting/domain"
)

// PayRules returns the saved pay rules. ok is false when none was saved.
func (s *Postgres) PayRules(ctx context.Context, facilityID string) (domain.PayRules, bool, error) {
	var r domain.PayRules
	var raw []byte
	err := s.pool.QueryRow(ctx, `SELECT (consult_share * 100)::int, (procedure_share * 100)::int, (tax_rate * 100)::int, payout_day, bank, updated_at
		FROM pay_rules WHERE facility_id = $1::uuid`, facilityID).Scan(&r.ConsultBP, &r.ProcedureBP, &r.TaxBP, &r.PayoutDay, &raw, &r.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.PayRules{}, false, nil
	}
	if err != nil {
		return domain.PayRules{}, false, fmt.Errorf("pay rules: %w", err)
	}
	if err := json.Unmarshal(raw, &r.Bank); err != nil {
		return domain.PayRules{}, false, fmt.Errorf("pay rules bank: %w", err)
	}
	if r.Bank == nil {
		r.Bank = map[string]string{}
	}
	return r, true, nil
}

// SavePayRules stores the rules (one row per facility).
func (s *Postgres) SavePayRules(ctx context.Context, facilityID, by string, r domain.PayRules) (domain.PayRules, error) {
	raw, _ := json.Marshal(r.Bank)
	_, err := s.pool.Exec(ctx, `INSERT INTO pay_rules (facility_id, consult_share, procedure_share, tax_rate, payout_day, bank, updated_by, updated_at)
		VALUES ($1::uuid, $2::numeric / 100, $3::numeric / 100, $4::numeric / 100, $5, $6, NULLIF($7, '')::uuid, now())
		ON CONFLICT (facility_id) DO UPDATE SET consult_share = EXCLUDED.consult_share, procedure_share = EXCLUDED.procedure_share, tax_rate = EXCLUDED.tax_rate,
			payout_day = EXCLUDED.payout_day, bank = EXCLUDED.bank, updated_by = EXCLUDED.updated_by, updated_at = now()`,
		facilityID, r.ConsultBP, r.ProcedureBP, r.TaxBP, r.PayoutDay, raw, by)
	if err != nil {
		return domain.PayRules{}, fmt.Errorf("save pay rules: %w", err)
	}
	out, _, err := s.PayRules(ctx, facilityID)
	return out, err
}

// Doctors lists the facility's doctors by name.
func (s *Postgres) Doctors(ctx context.Context, facilityID string) ([]domain.Doctor, error) {
	rows, err := s.pool.Query(ctx, `SELECT u.id::text, u.full_name FROM memberships m JOIN users u ON u.id = m.user_id
		WHERE m.facility_id = $1::uuid AND m.role = 'doctor' ORDER BY u.full_name, u.id`, facilityID)
	if err != nil {
		return nil, fmt.Errorf("doctors: %w", err)
	}
	defer rows.Close()
	var out []domain.Doctor
	for rows.Next() {
		var d domain.Doctor
		if err := rows.Scan(&d.ID, &d.Name); err != nil {
			return nil, fmt.Errorf("scan doctor: %w", err)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// DoctorName returns the name of a doctor of the facility.
func (s *Postgres) DoctorName(ctx context.Context, facilityID, userID string) (string, error) {
	var name string
	err := s.pool.QueryRow(ctx, `SELECT u.full_name FROM memberships m JOIN users u ON u.id = m.user_id
		WHERE m.facility_id = $1::uuid AND m.user_id::text = $2 AND m.role = 'doctor'`, facilityID, userID).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", domain.ErrUserNotFound
	}
	if err != nil {
		return "", fmt.Errorf("doctor name: %w", err)
	}
	return name, nil
}

const payoutCols = `p.id::text, p.doctor_id::text, COALESCE(d.full_name, ''), p.month, p.earned, p.tax, p.net, p.accrued_at,
	COALESCE(p.accrued_by::text, ''), COALESCE(ab.full_name, ''), p.paid_at, COALESCE(p.paid_by::text, ''), COALESCE(pb.full_name, '')`
const payoutFrom = ` FROM doctor_payouts p LEFT JOIN users d ON d.id = p.doctor_id LEFT JOIN users ab ON ab.id = p.accrued_by LEFT JOIN users pb ON pb.id = p.paid_by`

func scanPayout(r pgx.Row) (domain.Payout, error) {
	var p domain.Payout
	err := r.Scan(&p.ID, &p.DoctorID, &p.DoctorName, &p.Month, &p.Earned, &p.Tax, &p.Net, &p.AccruedAt, &p.AccruedByID, &p.AccruedBy, &p.PaidAt, &p.PaidByID, &p.PaidBy)
	return p, err
}

// CreatePayout stores a set-aside month; one per doctor and month.
func (s *Postgres) CreatePayout(ctx context.Context, facilityID, by string, p domain.Payout) (domain.Payout, error) {
	var id string
	err := s.pool.QueryRow(ctx, `INSERT INTO doctor_payouts (facility_id, doctor_id, month, earned, tax, net, accrued_at, accrued_by)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7, NULLIF($8, '')::uuid) RETURNING id::text`, facilityID, p.DoctorID, p.Month, p.Earned, p.Tax, p.Net, p.AccruedAt, by).Scan(&id)
	if isUnique(err, "doctor_payouts_month_uidx") {
		return domain.Payout{}, domain.ErrAlreadySetAside
	}
	if err != nil {
		return domain.Payout{}, fmt.Errorf("insert payout: %w", err)
	}
	return s.Payout(ctx, facilityID, id)
}

// Payout returns one payout.
func (s *Postgres) Payout(ctx context.Context, facilityID, id string) (domain.Payout, error) {
	p, err := scanPayout(s.pool.QueryRow(ctx, `SELECT `+payoutCols+payoutFrom+` WHERE p.facility_id = $1::uuid AND p.id::text = $2`, facilityID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Payout{}, domain.ErrPayoutNotFound
	}
	if err != nil {
		return domain.Payout{}, fmt.Errorf("payout: %w", err)
	}
	return p, nil
}

// PayoutFor returns the doctor's payout for the month, nil when none.
func (s *Postgres) PayoutFor(ctx context.Context, facilityID, doctorID, month string) (*domain.Payout, error) {
	p, err := scanPayout(s.pool.QueryRow(ctx, `SELECT `+payoutCols+payoutFrom+` WHERE p.facility_id = $1::uuid AND p.doctor_id::text = $2 AND p.month = $3`, facilityID, doctorID, month))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("payout for: %w", err)
	}
	return &p, nil
}

// ListPayouts lists payouts newest first. The cursor is base64 of "<accrued_at nanos>|<id>".
func (s *Postgres) ListPayouts(ctx context.Context, facilityID string, f domain.PayoutFilter) ([]domain.Payout, error) {
	var at time.Time
	var cid string
	if f.Cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(f.Cursor)
		parts := strings.SplitN(string(raw), "|", 2)
		if err != nil || len(parts) != 2 {
			return nil, domain.ErrInvalidCursor
		}
		n, err := strconv.ParseInt(parts[0], 10, 64)
		if err != nil || !uuidRe.MatchString(parts[1]) {
			return nil, domain.ErrInvalidCursor
		}
		at, cid = time.Unix(0, n).UTC(), parts[1]
	}
	rows, err := s.pool.Query(ctx, `SELECT `+payoutCols+payoutFrom+` WHERE p.facility_id = $1::uuid AND ($2 = '' OR p.month = $2) AND ($3 = '' OR p.doctor_id::text = $3)
		AND ($4 = '' OR ($4 = 'paid') = (p.paid_at IS NOT NULL)) AND ($5 = '' OR (p.accrued_at, p.id) < ($6::timestamptz, $5::uuid))
		ORDER BY p.accrued_at DESC, p.id DESC LIMIT $7`, facilityID, f.Month, f.DoctorID, f.Status, cid, at, f.Limit)
	if err != nil {
		return nil, fmt.Errorf("list payouts: %w", err)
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

// Pay records the payment once, after check approves the row read under its lock.
func (s *Postgres) Pay(ctx context.Context, facilityID, id, by string, at time.Time, check func(domain.Payout) error) (domain.Payout, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Payout{}, fmt.Errorf("begin pay: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	cur, err := scanPayout(tx.QueryRow(ctx, `SELECT `+payoutCols+payoutFrom+` WHERE p.facility_id = $1::uuid AND p.id::text = $2 FOR UPDATE OF p`, facilityID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Payout{}, domain.ErrPayoutNotFound
	}
	if err != nil {
		return domain.Payout{}, fmt.Errorf("lock payout: %w", err)
	}
	if cur.PaidAt != nil {
		return domain.Payout{}, domain.ErrAlreadyPaid
	}
	if err := check(cur); err != nil {
		return domain.Payout{}, err
	}
	if _, err := tx.Exec(ctx, `UPDATE doctor_payouts SET paid_at = $3, paid_by = NULLIF($4, '')::uuid WHERE facility_id = $1::uuid AND id = $2::uuid`, facilityID, cur.ID, at, by); err != nil {
		return domain.Payout{}, fmt.Errorf("pay payout: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Payout{}, fmt.Errorf("commit pay: %w", err)
	}
	return s.Payout(ctx, facilityID, cur.ID)
}

// PayoutsTouching lists payouts accrued or paid in [from, to).
func (s *Postgres) PayoutsTouching(ctx context.Context, facilityID string, from, to time.Time) ([]domain.Payout, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+payoutCols+payoutFrom+` WHERE p.facility_id = $1::uuid
		AND ((p.accrued_at >= $2 AND p.accrued_at < $3) OR (p.paid_at >= $2 AND p.paid_at < $3)) ORDER BY p.accrued_at`, facilityID, from, to)
	if err != nil {
		return nil, fmt.Errorf("payouts touching: %w", err)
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
