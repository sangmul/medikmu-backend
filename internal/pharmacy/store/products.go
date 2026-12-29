package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
)

// productSelect computes the stock figures from the batches in one query (no N+1). $1 is the facility, $2 the facility's date.
// sellable excludes expired and quarantined batches; total counts everything on the shelf.
const productSelect = `SELECT p.id::text, COALESCE(p.medicine_id, ''), p.name, p.strength, p.grp, p.unit, p.price, p.min_stock, p.rx_only, p.active,
	p.controlled, COALESCE(p.controlled_kind, ''), p.emergency, COALESCE(p.supplier_id::text, ''),
	COALESCE(b.sellable, 0)::int AS sellable, COALESCE(b.total, 0)::int AS total, COALESCE(to_char(b.nearest, 'YYYY-MM-DD'), ''), b.latest_cost, p.created_at, p.updated_at
	FROM products p
	LEFT JOIN LATERAL (
		SELECT sum(qty) FILTER (WHERE expiry >= $2::date AND quarantined_at IS NULL) AS sellable,
		       sum(qty) AS total,
		       min(expiry) FILTER (WHERE qty > 0 AND expiry >= $2::date AND quarantined_at IS NULL) AS nearest,
		       (array_agg(unit_cost ORDER BY received_at DESC, created_at DESC) FILTER (WHERE unit_cost IS NOT NULL))[1] AS latest_cost
		FROM batches WHERE facility_id = p.facility_id AND product_id = p.id) b ON true`

func scanProduct(r pgx.Row) (domain.Product, error) {
	var p domain.Product
	err := r.Scan(&p.ID, &p.MedicineID, &p.Name, &p.Strength, &p.Group, &p.Unit, &p.Price, &p.MinStock, &p.RxOnly, &p.Active, &p.Controlled, &p.ControlledKind,
		&p.Emergency, &p.SupplierID, &p.SellableQty, &p.TotalQty, &p.NearestExpiry, &p.LatestCost, &p.CreatedAt, &p.UpdatedAt)
	return p, err
}

// ListProducts returns up to Limit+1 products (the caller trims).
func (s *Postgres) ListProducts(ctx context.Context, facilityID string, q domain.ProductQuery) ([]domain.Product, error) {
	args := []any{facilityID, q.Today}
	where := []string{"p.facility_id = $1::uuid", "p.active = $3"}
	args = append(args, q.Active)
	add := func(cond string, v any) {
		args = append(args, v)
		where = append(where, strings.ReplaceAll(cond, "?", "$"+strconv.Itoa(len(args))))
	}
	if q.Q != "" {
		add(`(p.name ILIKE ? ESCAPE '\' OR p.strength ILIKE ? ESCAPE '\')`, like(q.Q))
	}
	if q.Group != "" {
		add("lower(p.grp) = lower(?)", q.Group)
	}
	if q.Controlled != nil {
		add("p.controlled = ?", *q.Controlled)
	}
	if q.Emergency != nil {
		add("p.emergency = ?", *q.Emergency)
	}
	if q.RxOnly != nil {
		add("p.rx_only = ?", *q.RxOnly)
	}
	if q.SupplierID != "" {
		add("p.supplier_id = ?::uuid", q.SupplierID)
	}
	switch q.Status {
	case domain.StockOut:
		where = append(where, "COALESCE(b.sellable, 0) <= 0")
	case domain.StockLow:
		where = append(where, "COALESCE(b.sellable, 0) > 0 AND COALESCE(b.sellable, 0) < p.min_stock")
	case domain.StockOK:
		where = append(where, "COALESCE(b.sellable, 0) > 0 AND COALESCE(b.sellable, 0) >= p.min_stock")
	}
	if q.Cursor != "" {
		parts := strings.Split(q.Cursor, "\x00")
		args = append(args, parts[0], parts[1], parts[2])
		n := len(args)
		where = append(where, fmt.Sprintf("(lower(p.name), lower(p.strength), p.id) > ($%d, $%d, $%d::uuid)", n-2, n-1, n))
	}
	rows, err := s.pool.Query(ctx, productSelect+` WHERE `+strings.Join(where, " AND ")+
		` ORDER BY lower(p.name), lower(p.strength), p.id LIMIT `+strconv.Itoa(q.Limit+1), args...)
	if err != nil {
		return nil, fmt.Errorf("list products: %w", err)
	}
	defer rows.Close()
	out := []domain.Product{}
	for rows.Next() {
		p, err := scanProduct(rows)
		if err != nil {
			return nil, fmt.Errorf("scan product: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// GetProduct returns one product of the facility.
func (s *Postgres) GetProduct(ctx context.Context, facilityID, id, today string) (domain.Product, error) {
	p, err := scanProduct(s.pool.QueryRow(ctx, productSelect+` WHERE p.facility_id = $1::uuid AND p.id = $3::uuid`, facilityID, today, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Product{}, domain.ErrProductNotFound
	}
	if err != nil {
		return domain.Product{}, fmt.Errorf("get product: %w", err)
	}
	return p, nil
}

func nullUUID(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// productError maps constraint violations of the products table.
func productError(op string, err error) error {
	code, constraint := pgCode(err)
	switch {
	case code == "23505" && constraint == "products_name_uidx":
		return domain.ErrProductExists
	case code == "23503" && constraint == "products_supplier_id_fkey":
		return domain.ErrSupplierNotFound
	case code == "23503" && constraint == "products_medicine_id_fkey":
		return &domain.ValidationError{Fields: map[string]string{"medicine_id": "obat tidak ada di formularium"}}
	}
	return fmt.Errorf("%s: %w", op, err)
}

// CreateProduct inserts a product.
func (s *Postgres) CreateProduct(ctx context.Context, facilityID, userID string, p domain.Product) (domain.Product, error) {
	var id string
	err := s.pool.QueryRow(ctx, `INSERT INTO products (facility_id, medicine_id, name, strength, grp, unit, price, min_stock, rx_only, controlled, controlled_kind, emergency, supplier_id, created_by)
		VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13::uuid, $14::uuid) RETURNING id::text`,
		facilityID, nullUUID(p.MedicineID), p.Name, p.Strength, p.Group, p.Unit, p.Price, p.MinStock, p.RxOnly, p.Controlled, nullUUID(p.ControlledKind), p.Emergency,
		nullUUID(p.SupplierID), userID).Scan(&id)
	if err != nil {
		return domain.Product{}, productError("create product", err)
	}
	return s.GetProduct(ctx, facilityID, id, "9999-12-31")
}

// UpdateProduct replaces a product inside one transaction that locks its row, so the stock check and the flag change cannot race a receipt.
func (s *Postgres) UpdateProduct(ctx context.Context, facilityID, id, today string, p domain.Product) (domain.Product, domain.Product, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return domain.Product{}, domain.Product{}, fmt.Errorf("update product: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var wasControlled, wasActive bool
	err = tx.QueryRow(ctx, `SELECT controlled, active FROM products WHERE facility_id = $1::uuid AND id = $2::uuid FOR UPDATE`, facilityID, id).Scan(&wasControlled, &wasActive)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Product{}, domain.Product{}, domain.ErrProductNotFound
	}
	if err != nil {
		return domain.Product{}, domain.Product{}, fmt.Errorf("lock product: %w", err)
	}
	if wasControlled != p.Controlled {
		var onHand int
		if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(qty), 0)::int FROM batches WHERE facility_id = $1::uuid AND product_id = $2::uuid`, facilityID, id).Scan(&onHand); err != nil {
			return domain.Product{}, domain.Product{}, fmt.Errorf("count stock: %w", err)
		}
		if onHand > 0 {
			return domain.Product{}, domain.Product{}, domain.ErrControlledHasStock
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE products SET medicine_id = $3, name = $4, strength = $5, grp = $6, unit = $7, price = $8, min_stock = $9, rx_only = $10,
		controlled = $11, controlled_kind = $12, emergency = $13, supplier_id = $14::uuid, active = $15, updated_at = now()
		WHERE facility_id = $1::uuid AND id = $2::uuid`,
		facilityID, id, nullUUID(p.MedicineID), p.Name, p.Strength, p.Group, p.Unit, p.Price, p.MinStock, p.RxOnly, p.Controlled, nullUUID(p.ControlledKind), p.Emergency,
		nullUUID(p.SupplierID), p.Active); err != nil {
		return domain.Product{}, domain.Product{}, productError("update product", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Product{}, domain.Product{}, fmt.Errorf("update product: %w", err)
	}
	out, err := s.GetProduct(ctx, facilityID, id, today)
	return out, domain.Product{Controlled: wasControlled, Active: wasActive}, err
}

// DeleteProduct deletes a product; batches, movements, sales, order lines and medication orders refer to it with ON DELETE RESTRICT.
func (s *Postgres) DeleteProduct(ctx context.Context, facilityID, id string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM products WHERE facility_id = $1::uuid AND id = $2::uuid`, facilityID, id)
	if code, _ := pgCode(err); code == "23503" {
		return domain.ErrProductInUse
	}
	if err != nil {
		return fmt.Errorf("delete product: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrProductNotFound
	}
	return nil
}

const batchSelect = `SELECT b.id::text, b.product_id::text, p.name, p.strength, b.batch_no, to_char(b.expiry, 'YYYY-MM-DD'), (b.expiry - $2::date)::int, b.qty,
	to_char(b.received_at, 'YYYY-MM-DD'), b.unit_cost, COALESCE(b.shelf, ''), COALESCE(b.quarantine_reason, ''), b.quarantined_at, COALESCE(b.quarantined_by::text, ''), COALESCE(u.full_name, '')
	FROM batches b JOIN products p ON p.id = b.product_id AND p.facility_id = b.facility_id LEFT JOIN users u ON u.id = b.quarantined_by`

func scanBatch(r pgx.Row) (domain.Batch, error) {
	var b domain.Batch
	var reason, byID, byName string
	var at *time.Time
	err := r.Scan(&b.ID, &b.ProductID, &b.ProductName, &b.Strength, &b.BatchNo, &b.Expiry, &b.DaysToExp, &b.Qty, &b.ReceivedAt, &b.UnitCost, &b.Shelf, &reason, &at, &byID, &byName)
	if err == nil && at != nil {
		b.Quarantine = &domain.Quarantine{Reason: reason, Since: *at, By: domain.Person{ID: byID, Name: byName}}
	}
	return b, err
}

// ProductBatches returns a product's batches with stock on hand, earliest expiry first.
func (s *Postgres) ProductBatches(ctx context.Context, facilityID, productID, today string) ([]domain.Batch, error) {
	rows, err := s.pool.Query(ctx, batchSelect+` WHERE b.facility_id = $1::uuid AND b.product_id = $3::uuid AND b.qty > 0 ORDER BY b.expiry, b.received_at, b.id`, facilityID, today, productID)
	if err != nil {
		return nil, fmt.Errorf("list product batches: %w", err)
	}
	defer rows.Close()
	out := []domain.Batch{}
	for rows.Next() {
		b, err := scanBatch(rows)
		if err != nil {
			return nil, fmt.Errorf("scan batch: %w", err)
		}
		out = append(out, b)
	}
	return out, rows.Err()
}
