// Package store persists the pharmacy data. Every query on tenant tables filters by facility_id.
package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
)

// Postgres implements domain.Store.
type Postgres struct{ pool *pgxpool.Pool }

var _ domain.Store = (*Postgres)(nil)

// New returns a store on pool.
func New(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

// pgCode returns the SQLSTATE of err and the violated constraint name.
func pgCode(err error) (code, constraint string) {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code, pe.ConstraintName
	}
	return "", ""
}

// like escapes s for ILIKE ... ESCAPE '\'.
func like(s string) string {
	return "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s) + "%"
}

// FacilityKind returns the facility's kind.
func (s *Postgres) FacilityKind(ctx context.Context, facilityID string) (string, error) {
	var kind string
	err := s.pool.QueryRow(ctx, `SELECT kind FROM facilities WHERE id = $1::uuid`, facilityID).Scan(&kind)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("facility kind: %w", err)
	}
	return kind, nil
}

// GetSettings reads the facility's pharmacy settings. They live in facility_settings, the row `PUT /facilities/current/settings`
// writes, so the two endpoints can never disagree (they used to be two tables, and dispensing read the one the web does not write).
func (s *Postgres) GetSettings(ctx context.Context, facilityID string) (string, bool, time.Time, bool, error) {
	var billing string
	var required bool
	var at time.Time
	err := s.pool.QueryRow(ctx, `SELECT pharmacy_billing, pharmacist_required, updated_at FROM facility_settings WHERE facility_id = $1::uuid`, facilityID).Scan(&billing, &required, &at)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, time.Time{}, false, nil
	}
	if err != nil {
		return "", false, time.Time{}, false, fmt.Errorf("get pharmacy settings: %w", err)
	}
	return billing, required, at, true, nil
}

// SaveSettings upserts the billing and pharmacist-only columns of the facility's settings row; the payment methods and the
// opt-in to receive prescriptions are left as they are.
func (s *Postgres) SaveSettings(ctx context.Context, facilityID, userID, billing string, required bool) (time.Time, error) {
	var at time.Time
	err := s.pool.QueryRow(ctx, `INSERT INTO facility_settings (facility_id, pharmacy_billing, pharmacist_required, updated_by)
		VALUES ($1::uuid, $2, $3, $4::uuid)
		ON CONFLICT (facility_id) DO UPDATE SET pharmacy_billing = EXCLUDED.pharmacy_billing, pharmacist_required = EXCLUDED.pharmacist_required,
			updated_by = EXCLUDED.updated_by, updated_at = now()
		RETURNING updated_at`, facilityID, billing, required, userID).Scan(&at)
	if err != nil {
		return time.Time{}, fmt.Errorf("save pharmacy settings: %w", err)
	}
	return at, nil
}

// supplierCols: outstanding is the sum of unpaid supplier invoices.
const supplierCols = `s.id::text, s.name, COALESCE(s.whatsapp, ''), COALESCE(s.contact, ''), s.credit_limit, s.verified, s.discount_pct::float8, s.discount_above, COALESCE((SELECT sum(i.amount) FROM supplier_invoices i WHERE i.facility_id = s.facility_id AND i.supplier_id = s.id AND i.status = 'unpaid'), 0)::bigint, s.created_at`

func scanSupplier(r pgx.Row) (domain.Supplier, error) {
	var v domain.Supplier
	err := r.Scan(&v.ID, &v.Name, &v.WhatsApp, &v.Contact, &v.CreditLimit, &v.Verified, &v.DiscountPct, &v.DiscountAbove, &v.Outstanding, &v.CreatedAt)
	return v, err
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// ListSuppliers returns up to Limit+1 suppliers (the caller trims).
func (s *Postgres) ListSuppliers(ctx context.Context, facilityID string, q domain.SupplierQuery) ([]domain.Supplier, error) {
	args := []any{facilityID}
	where := []string{"s.facility_id = $1::uuid", "s.archived_at IS NULL"}
	if q.Q != "" {
		args = append(args, like(q.Q))
		where = append(where, "s.name ILIKE $"+strconv.Itoa(len(args))+` ESCAPE '\'`)
	}
	if q.Verified != nil {
		args = append(args, *q.Verified)
		where = append(where, "s.verified = $"+strconv.Itoa(len(args)))
	}
	if q.Cursor != "" {
		name, id, _ := strings.Cut(q.Cursor, "\x00")
		args = append(args, name, id)
		where = append(where, fmt.Sprintf("(lower(s.name), s.id) > ($%d, $%d::uuid)", len(args)-1, len(args)))
	}
	rows, err := s.pool.Query(ctx, `SELECT `+supplierCols+` FROM suppliers s WHERE `+strings.Join(where, " AND ")+
		` ORDER BY lower(s.name), s.id LIMIT `+strconv.Itoa(q.Limit+1), args...)
	if err != nil {
		return nil, fmt.Errorf("list suppliers: %w", err)
	}
	defer rows.Close()
	out := []domain.Supplier{}
	for rows.Next() {
		v, err := scanSupplier(rows)
		if err != nil {
			return nil, fmt.Errorf("scan supplier: %w", err)
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// GetSupplier returns one supplier of the facility.
func (s *Postgres) GetSupplier(ctx context.Context, facilityID, id string) (domain.Supplier, error) {
	v, err := scanSupplier(s.pool.QueryRow(ctx, `SELECT `+supplierCols+` FROM suppliers s WHERE s.facility_id = $1::uuid AND s.id = $2::uuid AND s.archived_at IS NULL`, facilityID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Supplier{}, domain.ErrSupplierNotFound
	}
	if err != nil {
		return domain.Supplier{}, fmt.Errorf("get supplier: %w", err)
	}
	return v, nil
}

// CreateSupplier inserts a supplier; a duplicate name is ErrSupplierExists.
func (s *Postgres) CreateSupplier(ctx context.Context, facilityID, userID string, v domain.Supplier) (domain.Supplier, error) {
	var id string
	err := s.pool.QueryRow(ctx, `INSERT INTO suppliers (facility_id, name, whatsapp, contact, credit_limit, verified, discount_pct, discount_above, created_by)
		VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8, $9::uuid) RETURNING id::text`,
		facilityID, v.Name, nullIfEmpty(v.WhatsApp), nullIfEmpty(v.Contact), v.CreditLimit, v.Verified, v.DiscountPct, v.DiscountAbove, userID).Scan(&id)
	if code, _ := pgCode(err); code == "23505" {
		return domain.Supplier{}, domain.ErrSupplierExists
	}
	if err != nil {
		return domain.Supplier{}, fmt.Errorf("create supplier: %w", err)
	}
	return s.GetSupplier(ctx, facilityID, id)
}

// UpdateSupplier replaces a supplier's fields.
func (s *Postgres) UpdateSupplier(ctx context.Context, facilityID, id string, v domain.Supplier) (domain.Supplier, error) {
	tag, err := s.pool.Exec(ctx, `UPDATE suppliers SET name = $3, whatsapp = $4, contact = $5, credit_limit = $6, verified = $7, discount_pct = $8, discount_above = $9, updated_at = now()
		WHERE facility_id = $1::uuid AND id = $2::uuid AND archived_at IS NULL`,
		facilityID, id, v.Name, nullIfEmpty(v.WhatsApp), nullIfEmpty(v.Contact), v.CreditLimit, v.Verified, v.DiscountPct, v.DiscountAbove)
	if code, _ := pgCode(err); code == "23505" {
		return domain.Supplier{}, domain.ErrSupplierExists
	}
	if err != nil {
		return domain.Supplier{}, fmt.Errorf("update supplier: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return domain.Supplier{}, domain.ErrSupplierNotFound
	}
	return s.GetSupplier(ctx, facilityID, id)
}

// DeleteSupplier deletes a supplier; rows that refer to it (orders, invoices, products: ON DELETE RESTRICT) make it ErrSupplierInUse.
func (s *Postgres) DeleteSupplier(ctx context.Context, facilityID, id string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM suppliers WHERE facility_id = $1::uuid AND id = $2::uuid`, facilityID, id)
	if code, _ := pgCode(err); code == "23503" {
		return domain.ErrSupplierInUse
	}
	if err != nil {
		return fmt.Errorf("delete supplier: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrSupplierNotFound
	}
	return nil
}
