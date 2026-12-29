// Package store persists subscriptions, invoices and gateway payments. Every query filters by facility_id.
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
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/subscription/domain"
)

// Postgres implements domain.Store.
type Postgres struct{ pool *pgxpool.Pool }

var _ domain.Store = (*Postgres)(nil)

// New returns a store on pool.
func New(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

const subCols = `facility_id::text, to_char(trial_started_on, 'YYYY-MM-DD'), licence_kind, COALESCE(to_char(licence_paid_on, 'YYYY-MM-DD'), ''),
	COALESCE(support_id, ''), COALESCE(to_char(support_until, 'YYYY-MM-DD'), '')`

func scanSub(r pgx.Row) (domain.Subscription, error) {
	var s domain.Subscription
	err := r.Scan(&s.FacilityID, &s.TrialStartedOn, &s.LicenceKind, &s.LicencePaidOn, &s.SupportID, &s.SupportUntil)
	return s, err
}

const invCols = `id::text, facility_id::text, number, kind, COALESCE(support_id, ''), item, amount, status, to_char(issued_on, 'YYYY-MM-DD'), COALESCE(to_char(paid_on, 'YYYY-MM-DD'), '')`

func scanInv(r pgx.Row) (domain.Invoice, error) {
	var i domain.Invoice
	err := r.Scan(&i.ID, &i.FacilityID, &i.Number, &i.Kind, &i.SupportID, &i.Item, &i.Amount, &i.Status, &i.IssuedOn, &i.PaidOn)
	return i, err
}

const payCols = `id::text, invoice_id::text, facility_id::text, provider, provider_ref, method, amount, status, COALESCE(flag, ''), COALESCE(va_number, ''), COALESCE(qr_string, ''), created_at, expires_at, settled_at`

func scanPay(r pgx.Row) (domain.Payment, error) {
	var p domain.Payment
	err := r.Scan(&p.ID, &p.InvoiceID, &p.FacilityID, &p.Provider, &p.ProviderRef, &p.Method, &p.Amount, &p.Status, &p.Flag, &p.VANumber, &p.QRString, &p.CreatedAt, &p.ExpiresAt, &p.SettledAt)
	return p, err
}

func number(seq int64) string { return fmt.Sprintf("MDK-%04d", seq) }

// Ensure creates the subscription and the licence invoice once.
func (s *Postgres) Ensure(ctx context.Context, facilityID string, sub domain.Subscription, licence domain.Invoice) (domain.Subscription, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Subscription{}, fmt.Errorf("ensure subscription: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx, `INSERT INTO subscriptions (facility_id, trial_started_on, licence_kind, invoice_seq) VALUES ($1::uuid, $2::date, $3, 1) ON CONFLICT DO NOTHING`,
		facilityID, sub.TrialStartedOn, sub.LicenceKind)
	if err != nil {
		return domain.Subscription{}, fmt.Errorf("insert subscription: %w", err)
	}
	if tag.RowsAffected() == 1 {
		if _, err := tx.Exec(ctx, `INSERT INTO invoices (facility_id, number, kind, item, amount, issued_on) VALUES ($1::uuid, $2, 'licence', $3, $4, $5::date)`,
			facilityID, number(1), licence.Item, licence.Amount, licence.IssuedOn); err != nil {
			return domain.Subscription{}, fmt.Errorf("insert licence invoice: %w", err)
		}
	}
	out, err := scanSub(tx.QueryRow(ctx, `SELECT `+subCols+` FROM subscriptions WHERE facility_id = $1::uuid`, facilityID))
	if err != nil {
		return domain.Subscription{}, fmt.Errorf("get subscription: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Subscription{}, fmt.Errorf("ensure subscription: %w", err)
	}
	return out, nil
}

// Invoice returns an invoice with its latest payment.
func (s *Postgres) Invoice(ctx context.Context, facilityID, id string) (domain.Invoice, error) {
	inv, err := scanInv(s.pool.QueryRow(ctx, `SELECT `+invCols+` FROM invoices WHERE id::text = $1 AND facility_id = $2::uuid`, id, facilityID))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Invoice{}, domain.ErrInvoiceNotFound
	}
	if err != nil {
		return domain.Invoice{}, fmt.Errorf("get invoice: %w", err)
	}
	p, err := scanPay(s.pool.QueryRow(ctx, `SELECT `+payCols+` FROM invoice_payments WHERE invoice_id = $1::uuid AND facility_id = $2::uuid ORDER BY (status = 'paid') DESC, created_at DESC, id DESC LIMIT 1`, inv.ID, facilityID))
	if err == nil {
		inv.Payment = &p
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return domain.Invoice{}, fmt.Errorf("latest payment: %w", err)
	}
	return inv, nil
}

// Invoices lists newest first.
func (s *Postgres) Invoices(ctx context.Context, facilityID, status string, limit int, cursor string) ([]domain.Invoice, string, error) {
	args := []any{facilityID}
	where := []string{"facility_id = $1::uuid"}
	if status != "" {
		args = append(args, status)
		where = append(where, "status = $"+strconv.Itoa(len(args)))
	}
	if cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(cursor)
		issued, num, ok := strings.Cut(string(raw), "|")
		if err != nil || !ok {
			return nil, "", domain.ErrInvalidCursor
		}
		args = append(args, issued, num)
		where = append(where, fmt.Sprintf("(issued_on, number) < ($%d::date, $%d)", len(args)-1, len(args)))
	}
	if limit < 1 {
		limit = domain.DefaultLimit
	}
	rows, err := s.pool.Query(ctx, `SELECT `+invCols+` FROM invoices WHERE `+strings.Join(where, " AND ")+` ORDER BY issued_on DESC, number DESC LIMIT `+strconv.Itoa(limit+1), args...)
	if err != nil {
		return nil, "", fmt.Errorf("list invoices: %w", err)
	}
	defer rows.Close()
	out := []domain.Invoice{}
	for rows.Next() {
		i, err := scanInv(rows)
		if err != nil {
			return nil, "", fmt.Errorf("scan invoice: %w", err)
		}
		out = append(out, i)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("list invoices: %w", err)
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		last := out[limit-1]
		next = base64.RawURLEncoding.EncodeToString([]byte(last.IssuedOn + "|" + last.Number))
	}
	return out, next, nil
}

// OrderSupport adds an unpaid support invoice.
func (s *Postgres) OrderSupport(ctx context.Context, facilityID string, plan domain.SupportPlan, issuedOn string) (domain.Invoice, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Invoice{}, fmt.Errorf("order support: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var paidOn *string
	var seq int64
	if err := tx.QueryRow(ctx, `SELECT to_char(licence_paid_on, 'YYYY-MM-DD'), invoice_seq FROM subscriptions WHERE facility_id = $1::uuid FOR UPDATE`, facilityID).Scan(&paidOn, &seq); err != nil {
		return domain.Invoice{}, fmt.Errorf("lock subscription: %w", err)
	}
	if paidOn == nil {
		return domain.Invoice{}, domain.ErrLicenceUnpaid
	}
	var open bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM invoices WHERE facility_id = $1::uuid AND kind = 'support' AND status = 'unpaid')`, facilityID).Scan(&open); err != nil {
		return domain.Invoice{}, fmt.Errorf("open support: %w", err)
	}
	if open {
		return domain.Invoice{}, domain.ErrSupportInvoiceOpen
	}
	seq++
	if _, err := tx.Exec(ctx, `UPDATE subscriptions SET invoice_seq = $2 WHERE facility_id = $1::uuid`, facilityID, seq); err != nil {
		return domain.Invoice{}, fmt.Errorf("bump invoice number: %w", err)
	}
	inv, err := scanInv(tx.QueryRow(ctx, `INSERT INTO invoices (facility_id, number, kind, support_id, item, amount, issued_on) VALUES ($1::uuid, $2, 'support', $3, $4, $5, $6::date) RETURNING `+invCols,
		facilityID, number(seq), plan.ID, plan.Name+", 1 year", plan.Yearly, issuedOn))
	if err != nil {
		return domain.Invoice{}, fmt.Errorf("insert support invoice: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Invoice{}, fmt.Errorf("order support: %w", err)
	}
	return inv, nil
}

// CreatePayment starts a payment on an unpaid invoice.
func (s *Postgres) CreatePayment(ctx context.Context, facilityID, invoiceID, method string, now time.Time, build func(domain.Payment) (domain.Payment, error)) (domain.Payment, bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Payment{}, false, fmt.Errorf("create payment: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	inv, err := scanInv(tx.QueryRow(ctx, `SELECT `+invCols+` FROM invoices WHERE id::text = $1 AND facility_id = $2::uuid FOR UPDATE`, invoiceID, facilityID))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Payment{}, false, domain.ErrInvoiceNotFound
	}
	if err != nil {
		return domain.Payment{}, false, fmt.Errorf("lock invoice: %w", err)
	}
	if inv.Status == domain.InvoicePaid {
		return domain.Payment{}, false, domain.ErrInvoicePaid
	}
	if _, err := tx.Exec(ctx, `UPDATE invoice_payments SET status = 'expired' WHERE invoice_id = $1::uuid AND status = 'pending' AND (method <> $2 OR expires_at <= $3)`, inv.ID, method, now); err != nil {
		return domain.Payment{}, false, fmt.Errorf("expire payments: %w", err)
	}
	if live, err := scanPay(tx.QueryRow(ctx, `SELECT `+payCols+` FROM invoice_payments WHERE invoice_id = $1::uuid AND status = 'pending' AND method = $2 AND expires_at > $3 ORDER BY created_at DESC LIMIT 1`, inv.ID, method, now)); err == nil {
		if err := tx.Commit(ctx); err != nil {
			return domain.Payment{}, false, fmt.Errorf("create payment: %w", err)
		}
		return live, true, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return domain.Payment{}, false, fmt.Errorf("live payment: %w", err)
	}
	var id string
	if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&id); err != nil {
		return domain.Payment{}, false, fmt.Errorf("payment id: %w", err)
	}
	p, err := build(domain.Payment{ID: id, InvoiceID: inv.ID, FacilityID: facilityID, Method: method, Amount: inv.Amount, CreatedAt: now})
	if err != nil {
		return domain.Payment{}, false, err
	}
	out, err := scanPay(tx.QueryRow(ctx, `INSERT INTO invoice_payments (id, invoice_id, facility_id, provider, provider_ref, method, amount, va_number, qr_string, created_at, expires_at)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, $6, $7, NULLIF($8, ''), NULLIF($9, ''), $10, $11) RETURNING `+payCols,
		p.ID, p.InvoiceID, facilityID, p.Provider, p.ProviderRef, p.Method, p.Amount, p.VANumber, p.QRString, now, p.ExpiresAt))
	if err != nil {
		return domain.Payment{}, false, fmt.Errorf("insert payment: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Payment{}, false, fmt.Errorf("create payment: %w", err)
	}
	return out, false, nil
}

// Payment returns a payment of the facility, expiring it on read when its time has passed.
func (s *Postgres) Payment(ctx context.Context, facilityID, id string, now time.Time) (domain.Payment, error) {
	p, err := scanPay(s.pool.QueryRow(ctx, `SELECT `+payCols+` FROM invoice_payments WHERE id::text = $1 AND facility_id = $2::uuid`, id, facilityID))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Payment{}, domain.ErrPaymentNotFound
	}
	if err != nil {
		return domain.Payment{}, fmt.Errorf("get payment: %w", err)
	}
	if p.Status == domain.PayPending && !p.ExpiresAt.After(now) {
		p.Status = domain.PayExpired // shown as expired; a late settlement from the gateway can still settle it
	}
	return p, nil
}

func isUUIDError(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "22P02"
}

// Settle applies a verified callback to its payment, in one transaction, idempotently.
func (s *Postgres) Settle(ctx context.Context, st domain.Settlement, today string, now time.Time) (domain.SettleResult, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.SettleResult{}, fmt.Errorf("settle: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := scanPay(tx.QueryRow(ctx, `SELECT `+payCols+` FROM invoice_payments WHERE id::text = $1 FOR UPDATE`, st.PaymentID))
	if errors.Is(err, pgx.ErrNoRows) || (err != nil && isUUIDError(err)) {
		return domain.SettleResult{}, nil
	}
	if err != nil {
		return domain.SettleResult{}, fmt.Errorf("lock payment: %w", err)
	}
	res := domain.SettleResult{Found: true, FacilityID: p.FacilityID, InvoiceID: p.InvoiceID}
	raw, _ := json.Marshal(st.Raw)
	setRaw := func(status, flag string) error {
		_, err := tx.Exec(ctx, `UPDATE invoice_payments SET status = $2, flag = NULLIF($3, ''), raw_webhook = $4::jsonb, provider_ref = CASE WHEN $5 <> '' THEN $5 ELSE provider_ref END WHERE id = $1::uuid`,
			p.ID, status, flag, string(raw), st.TxID)
		return err
	}
	switch st.Status {
	case domain.WebhookExpired, domain.WebhookFailed:
		if p.Status == domain.PayPending {
			status := domain.PayExpired
			if st.Status == domain.WebhookFailed {
				status = domain.PayFailed
			}
			if err := setRaw(status, ""); err != nil {
				return domain.SettleResult{}, fmt.Errorf("close payment: %w", err)
			}
		}
	case domain.WebhookSettled:
		if p.Status == domain.PayPaid {
			break // a replay
		}
		if st.Amount != p.Amount {
			if err := setRaw(p.Status, domain.FlagAmountMismatch); err != nil {
				return domain.SettleResult{}, fmt.Errorf("flag payment: %w", err)
			}
			res.Flag = domain.FlagAmountMismatch
			break
		}
		inv, err := scanInv(tx.QueryRow(ctx, `SELECT `+invCols+` FROM invoices WHERE id = $1::uuid AND facility_id = $2::uuid FOR UPDATE`, p.InvoiceID, p.FacilityID))
		if err != nil {
			return domain.SettleResult{}, fmt.Errorf("lock invoice: %w", err)
		}
		if inv.Status == domain.InvoicePaid {
			if err := setRaw(p.Status, domain.FlagDuplicate); err != nil {
				return domain.SettleResult{}, fmt.Errorf("flag payment: %w", err)
			}
			res.Flag = domain.FlagDuplicate
			break
		}
		if _, err := tx.Exec(ctx, `UPDATE invoice_payments SET status = 'paid', flag = NULL, settled_at = $2, raw_webhook = $3::jsonb, provider_ref = CASE WHEN $4 <> '' THEN $4 ELSE provider_ref END WHERE id = $1::uuid`,
			p.ID, now, string(raw), st.TxID); err != nil {
			return domain.SettleResult{}, fmt.Errorf("settle payment: %w", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE invoice_payments SET status = 'expired' WHERE invoice_id = $1::uuid AND id <> $2::uuid AND status = 'pending'`, p.InvoiceID, p.ID); err != nil {
			return domain.SettleResult{}, fmt.Errorf("close other payments: %w", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE invoices SET status = 'paid', paid_on = $2::date WHERE id = $1::uuid`, inv.ID, today); err != nil {
			return domain.SettleResult{}, fmt.Errorf("mark invoice paid: %w", err)
		}
		if inv.Kind == domain.InvoiceLicence {
			_, err = tx.Exec(ctx, `UPDATE subscriptions SET licence_paid_on = $2::date WHERE facility_id = $1::uuid`, p.FacilityID, today)
		} else {
			// One year after the later of today and the current end date.
			_, err = tx.Exec(ctx, `UPDATE subscriptions SET support_id = $2, support_until = (GREATEST($3::date, COALESCE(support_until, $3::date)) + interval '1 year')::date WHERE facility_id = $1::uuid`,
				p.FacilityID, inv.SupportID, today)
		}
		if err != nil {
			return domain.SettleResult{}, fmt.Errorf("apply invoice: %w", err)
		}
		res.Paid = true
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.SettleResult{}, fmt.Errorf("settle: %w", err)
	}
	return res, nil
}
