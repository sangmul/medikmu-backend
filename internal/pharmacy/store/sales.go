package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
)

// ControlledIn says which of the products are controlled.
func (s *Postgres) ControlledIn(ctx context.Context, facilityID string, ids []string) (map[string]bool, error) {
	rows, err := s.pool.Query(ctx, `SELECT id::text FROM products WHERE facility_id = $1::uuid AND id = ANY($2::uuid[]) AND controlled`, facilityID, ids)
	if err != nil {
		return nil, fmt.Errorf("controlled products: %w", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

type saleProduct struct {
	name, strength, unit string
	price                int64
	controlled           bool
}

// CompleteSale deducts the stock and writes the sale in one transaction (the caller's, when the context carries one).
// The bool is false when nothing was stored as a sale: an unpriced compound only (NoSale), or a repeat of a hand-over.
func (s *Postgres) CompleteSale(ctx context.Context, facilityID, userID string, in domain.SaleInput) (domain.Sale, bool, error) {
	var out domain.Sale
	var created bool
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		if in.PrescriptionID != "" {
			var id string
			err := tx.QueryRow(ctx, `SELECT id::text FROM sales WHERE facility_id = $1::uuid AND prescription_id = $2::uuid`, facilityID, in.PrescriptionID).Scan(&id)
			if err == nil {
				out, err = getSale(ctx, tx, facilityID, id)
				return err
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("find sale: %w", err)
			}
		}
		products := map[string]saleProduct{}
		if len(in.Lines) > 0 {
			ids := productIDs(in.Lines)
			rows, err := tx.Query(ctx, `SELECT id::text, name, strength, unit, price, controlled FROM products WHERE facility_id = $1::uuid AND id = ANY($2::uuid[])`, facilityID, ids)
			if err != nil {
				return fmt.Errorf("load products: %w", err)
			}
			for rows.Next() {
				var id string
				var p saleProduct
				if err := rows.Scan(&id, &p.name, &p.strength, &p.unit, &p.price, &p.controlled); err != nil {
					rows.Close()
					return err
				}
				products[id] = p
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
		}
		witness := map[string]string{}
		for _, l := range in.Lines {
			p, ok := products[l.ProductID]
			if !ok {
				return domain.ErrProductNotFound
			}
			if p.controlled {
				if in.WitnessID == "" {
					return domain.ErrWitnessRequired
				}
				witness[l.ProductID] = in.WitnessID
			}
		}
		var allocs []domain.Allocation
		if len(in.Lines) > 0 {
			var err error
			allocs, err = deductTx(ctx, tx, facilityID, userID, domain.DeductInput{Type: domain.MoveDispense, Ref: in.RxNumber, Lines: in.Lines, Today: in.Today}, witness)
			if err != nil {
				return err
			}
		}
		if in.NoSale {
			return nil
		}
		// money
		var value int64
		items := make([]domain.SaleItem, 0, len(in.Lines))
		for _, l := range in.Lines {
			p := products[l.ProductID]
			items = append(items, domain.SaleItem{ProductID: l.ProductID, Name: p.name, Strength: p.strength, Unit: p.unit, Qty: l.Qty, UnitPrice: p.price})
			value += int64(l.Qty) * p.price
		}
		for _, f := range in.Fees {
			value += f.Amount
		}
		method, total, paid, change, err := domain.PriceSale(value, in.Method, in.Paid, in.Covered, in.Billed)
		if err != nil {
			return err
		}
		var year int
		if _, err := fmt.Sscanf(in.Today, "%d", &year); err != nil {
			return fmt.Errorf("sale year: %w", err)
		}
		var seq int
		if err := tx.QueryRow(ctx, `INSERT INTO sale_counters (facility_id, year, last) VALUES ($1::uuid, $2, 1)
			ON CONFLICT (facility_id, year) DO UPDATE SET last = sale_counters.last + 1 RETURNING last`, facilityID, year).Scan(&seq); err != nil {
			return fmt.Errorf("sale counter: %w", err)
		}
		number := fmt.Sprintf("INV-%02d-%05d", year%100, seq)
		var lineID string
		if in.Billed && value > 0 && in.OnNumber != nil {
			if lineID, err = in.OnNumber(ctx, number, value); err != nil {
				return err
			}
		}
		var cost int64
		costKnown := true
		for _, a := range allocs {
			if a.UnitCost == nil {
				costKnown = false
				continue
			}
			cost += int64(a.Qty) * *a.UnitCost
		}
		var saleID string
		if err := tx.QueryRow(ctx, `INSERT INTO sales (facility_id, number, source, prescription_id, rx_number, customer, method, value, total, paid, change, bpjs_covered,
			billing_note, cost, cost_known, visit_bill_line_id, served_by)
			VALUES ($1::uuid, $2, $3, $4::uuid, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16::uuid, $17::uuid) RETURNING id::text`,
			facilityID, number, in.Source, nullUUID(in.PrescriptionID), nullIfEmpty(in.RxNumber), in.Customer, method, value, total, paid, change, in.Covered,
			nullIfEmpty(in.BillingNote), cost, costKnown, nullUUID(lineID), nullUUID(userID)).Scan(&saleID); err != nil {
			return fmt.Errorf("insert sale: %w", err)
		}
		for i, it := range items {
			if _, err := tx.Exec(ctx, `INSERT INTO sale_items (sale_id, facility_id, position, product_id, name, strength, unit, qty, unit_price) VALUES ($1::uuid, $2::uuid, $3, $4::uuid, $5, $6, $7, $8, $9)`,
				saleID, facilityID, i, it.ProductID, it.Name, it.Strength, it.Unit, it.Qty, it.UnitPrice); err != nil {
				return fmt.Errorf("insert sale item: %w", err)
			}
		}
		for i, f := range in.Fees {
			if _, err := tx.Exec(ctx, `INSERT INTO sale_fees (sale_id, facility_id, position, label, amount) VALUES ($1::uuid, $2::uuid, $3, $4, $5)`, saleID, facilityID, i, f.Label, f.Amount); err != nil {
				return fmt.Errorf("insert sale fee: %w", err)
			}
		}
		for i, a := range allocs {
			if _, err := tx.Exec(ctx, `INSERT INTO sale_allocations (sale_id, facility_id, position, product_id, batch_id, batch_no, expiry, qty, unit_cost)
				SELECT $1::uuid, $2::uuid, $3, $4::uuid, b.id, b.batch_no, b.expiry, $5, $6 FROM batches b WHERE b.id = $7::uuid AND b.facility_id = $2::uuid`,
				saleID, facilityID, i, a.ProductID, a.Qty, a.UnitCost, a.BatchID); err != nil {
				return fmt.Errorf("insert sale allocation: %w", err)
			}
		}
		out, err = getSale(ctx, tx, facilityID, saleID)
		created = err == nil
		return err
	})
	if err != nil {
		return domain.Sale{}, false, err
	}
	return out, created, nil
}

// GetSale reads a sale of the facility.
func (s *Postgres) GetSale(ctx context.Context, facilityID, id string) (domain.Sale, error) {
	return getSale(ctx, s.pool, facilityID, id)
}

func getSale(ctx context.Context, q querier, facilityID, id string) (domain.Sale, error) {
	var sl domain.Sale
	var rx, note, line, by, byName *string
	err := q.QueryRow(ctx, `SELECT s.id::text, s.number, s.source, s.prescription_id::text, s.rx_number, s.at, s.customer, s.method, s.value, s.total, s.paid, s.change,
		s.bpjs_covered, s.billing_note, s.cost, s.cost_known, s.visit_bill_line_id::text, s.served_by::text, u.full_name
		FROM sales s LEFT JOIN users u ON u.id = s.served_by WHERE s.facility_id = $1::uuid AND s.id = $2::uuid`, facilityID, id).
		Scan(&sl.ID, &sl.Number, &sl.Source, new(*string), &rx, &sl.At, &sl.Customer, &sl.Method, &sl.Value, &sl.Total, &sl.Paid, &sl.Change,
			&sl.BPJSCovered, &note, &sl.Cost, &sl.CostKnown, &line, &by, &byName)
	if errors.Is(err, pgx.ErrNoRows) {
		return sl, domain.ErrSaleNotFound
	}
	if err != nil {
		return sl, fmt.Errorf("get sale: %w", err)
	}
	sl.At = sl.At.UTC()
	deref := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	sl.RxNumber, sl.BillingNote, sl.VisitBillLineID, sl.ServedByID, sl.ServedByName = deref(rx), deref(note), deref(line), deref(by), deref(byName)
	sl.Items, sl.Fees, sl.Allocations = []domain.SaleItem{}, []domain.SaleFee{}, []domain.SaleAllocation{}
	rows, err := q.Query(ctx, `SELECT product_id::text, name, strength, unit, qty, unit_price FROM sale_items WHERE sale_id = $1::uuid AND facility_id = $2::uuid ORDER BY position`, id, facilityID)
	if err != nil {
		return sl, fmt.Errorf("sale items: %w", err)
	}
	for rows.Next() {
		var it domain.SaleItem
		if err := rows.Scan(&it.ProductID, &it.Name, &it.Strength, &it.Unit, &it.Qty, &it.UnitPrice); err != nil {
			rows.Close()
			return sl, err
		}
		sl.Items = append(sl.Items, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return sl, err
	}
	rows, err = q.Query(ctx, `SELECT label, amount FROM sale_fees WHERE sale_id = $1::uuid AND facility_id = $2::uuid ORDER BY position`, id, facilityID)
	if err != nil {
		return sl, fmt.Errorf("sale fees: %w", err)
	}
	for rows.Next() {
		var f domain.SaleFee
		if err := rows.Scan(&f.Label, &f.Amount); err != nil {
			rows.Close()
			return sl, err
		}
		sl.Fees = append(sl.Fees, f)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return sl, err
	}
	rows, err = q.Query(ctx, `SELECT product_id::text, batch_id::text, batch_no, expiry::text, qty, unit_cost, returned FROM sale_allocations WHERE sale_id = $1::uuid AND facility_id = $2::uuid ORDER BY position`, id, facilityID)
	if err != nil {
		return sl, fmt.Errorf("sale allocations: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var a domain.SaleAllocation
		if err := rows.Scan(&a.ProductID, &a.BatchID, &a.BatchNo, &a.Expiry, &a.Qty, &a.UnitCost, &a.Returned); err != nil {
			return sl, err
		}
		sl.Allocations = append(sl.Allocations, a)
	}
	return sl, rows.Err()
}
