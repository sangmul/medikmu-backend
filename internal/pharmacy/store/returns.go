package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
)

type allocRow struct {
	id, productID, batchID string
	qty, returned          int
	cost                   *int64
}

// CreateReturn books a return against a sale in one transaction: the sale row is locked, the units go back to the batches they
// came from (newest allocation first), and with restock a `return` movement is written per batch.
func (s *Postgres) CreateReturn(ctx context.Context, facilityID, userID, saleID string, in domain.ReturnInput) (domain.SaleReturn, error) {
	var out domain.SaleReturn
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var number, method string
		var bpjs bool
		err := tx.QueryRow(ctx, `SELECT number, method, bpjs_covered FROM sales WHERE facility_id = $1::uuid AND id = $2::uuid FOR UPDATE`, facilityID, saleID).Scan(&number, &method, &bpjs)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrSaleNotFound
		}
		if err != nil {
			return fmt.Errorf("lock sale: %w", err)
		}
		if method == domain.MethodVisitBill {
			return domain.ErrVisitBillSaleReturn
		}
		sale, err := getSale(ctx, tx, facilityID, saleID)
		if err != nil {
			return err
		}
		price, name := map[string]int64{}, map[string]string{}
		for _, it := range sale.Items {
			if _, ok := price[it.ProductID]; !ok {
				price[it.ProductID], name[it.ProductID] = it.UnitPrice, it.Name
			}
		}
		left := map[string]int{}
		for _, r := range sale.Returnable {
			left[r.ProductID] = r.Qty
		}
		want := map[string]int{}
		var order []string
		for _, l := range in.Items {
			if _, ok := price[l.ProductID]; !ok {
				return domain.ErrItemNotOnSale
			}
			if l.Qty <= 0 {
				continue
			}
			if _, seen := want[l.ProductID]; !seen {
				order = append(order, l.ProductID)
			}
			want[l.ProductID] += l.Qty
		}
		if len(order) == 0 {
			return domain.ErrNothingToReturn
		}
		var items []domain.ReturnItem
		var amount int64
		for _, id := range order {
			if want[id] > left[id] {
				return &domain.ExceedsReturnableError{ProductID: id, Max: left[id]}
			}
			a := int64(want[id]) * price[id]
			if bpjs {
				a = 0 // a covered sale refunded nothing: the patient paid nothing
			}
			items = append(items, domain.ReturnItem{ProductID: id, Name: name[id], Qty: want[id], Amount: a})
			amount += a
		}
		// the batches: newest allocation first
		rows, err := tx.Query(ctx, `SELECT id::text, product_id::text, batch_id::text, qty, returned, unit_cost FROM sale_allocations
			WHERE sale_id = $1::uuid AND facility_id = $2::uuid ORDER BY position DESC FOR UPDATE`, saleID, facilityID)
		if err != nil {
			return fmt.Errorf("lock allocations: %w", err)
		}
		var allocs []allocRow
		for rows.Next() {
			var a allocRow
			if err := rows.Scan(&a.id, &a.productID, &a.batchID, &a.qty, &a.returned, &a.cost); err != nil {
				rows.Close()
				return err
			}
			allocs = append(allocs, a)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		type back struct {
			alloc allocRow
			qty   int
		}
		var plan []back
		for _, id := range order {
			remaining := want[id]
			for _, a := range allocs {
				if remaining == 0 {
					break
				}
				if a.productID != id || a.qty-a.returned <= 0 {
					continue
				}
				take := min(remaining, a.qty-a.returned)
				plan = append(plan, back{a, take})
				remaining -= take
			}
			if remaining > 0 {
				return domain.ErrNoBatchRecord
			}
		}
		// controlled products need the witness on the way back
		controlled, err := s.ControlledIn(ctx, facilityID, order)
		if err != nil {
			return err
		}
		var cost int64
		// batches in id order so two returns never lock them in opposite orders
		sortedPlan := append([]back(nil), plan...)
		for i := 1; i < len(sortedPlan); i++ {
			for j := i; j > 0 && sortedPlan[j].alloc.batchID < sortedPlan[j-1].alloc.batchID; j-- {
				sortedPlan[j], sortedPlan[j-1] = sortedPlan[j-1], sortedPlan[j]
			}
		}
		for _, b := range sortedPlan {
			if _, err := tx.Exec(ctx, `UPDATE sale_allocations SET returned = returned + $2 WHERE id = $1::uuid`, b.alloc.id, b.qty); err != nil {
				return fmt.Errorf("mark returned: %w", err)
			}
			if !in.Restock {
				continue
			}
			bt, err := lockBatch(ctx, tx, facilityID, b.alloc.batchID)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE batches SET qty = qty + $3, updated_at = now() WHERE facility_id = $1::uuid AND id = $2::uuid`, facilityID, bt.id, b.qty); err != nil {
				return fmt.Errorf("restock batch: %w", err)
			}
			witness := ""
			if controlled[b.alloc.productID] {
				witness = in.WitnessID
			}
			if _, err := insertMovement(ctx, tx, facilityID, userID, newMovement{productID: bt.productID, batchID: bt.id, batchNo: bt.batchNo, typ: domain.MoveReturn, qty: b.qty,
				reason: "Return: " + in.Reason, ref: number, cost: bt.cost, witnessID: witness}); err != nil {
				return err
			}
			if b.alloc.cost != nil {
				cost += int64(b.qty) * *b.alloc.cost
			}
		}
		var id string
		if err := tx.QueryRow(ctx, `INSERT INTO sale_returns (sale_id, facility_id, by_user_id, reason, restock, amount, cost, witness_user_id)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, $6, $7, $8::uuid) RETURNING id::text`, saleID, facilityID, nullUUID(userID), in.Reason, in.Restock, amount, cost, nullUUID(in.WitnessID)).Scan(&id); err != nil {
			return fmt.Errorf("insert return: %w", err)
		}
		for i, it := range items {
			if _, err := tx.Exec(ctx, `INSERT INTO sale_return_items (return_id, facility_id, position, product_id, name, qty, amount) VALUES ($1::uuid, $2::uuid, $3, $4::uuid, $5, $6, $7)`,
				id, facilityID, i, it.ProductID, it.Name, it.Qty, it.Amount); err != nil {
				return fmt.Errorf("insert return item: %w", err)
			}
		}
		after, err := getSale(ctx, tx, facilityID, saleID)
		if err != nil {
			return err
		}
		for _, r := range after.Returns {
			if r.ID == id {
				out = r
			}
		}
		return nil
	})
	if err != nil {
		return domain.SaleReturn{}, err
	}
	return out, nil
}

// likeEscape makes user text safe inside a LIKE pattern.
func likeEscape(v string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(v)
}

const saleBase = `WITH base AS (
	SELECT s.id, s.number, s.source, COALESCE(s.rx_number, '') AS rx_number, s.customer, s.method, s.at, s.total, s.value, COALESCE(u.full_name, '') AS served_by,
	       (s.at AT TIME ZONE 'Asia/Jakarta')::date AS day,
	       COALESCE((SELECT sum(r.amount) FROM sale_returns r WHERE r.sale_id = s.id), 0) AS refunded,
	       CASE WHEN COALESCE((SELECT sum(ri.qty) FROM sale_return_items ri JOIN sale_returns r ON r.id = ri.return_id WHERE r.sale_id = s.id), 0) = 0 THEN 'complete'
	            WHEN (SELECT sum(ri.qty) FROM sale_return_items ri JOIN sale_returns r ON r.id = ri.return_id WHERE r.sale_id = s.id) >= (SELECT sum(i.qty) FROM sale_items i WHERE i.sale_id = s.id) THEN 'returned'
	            ELSE 'partly_returned' END AS state
	FROM sales s LEFT JOIN users u ON u.id = s.served_by WHERE s.facility_id = $1::uuid)
`

// ListSales returns up to Limit+1 sales, newest first, and the totals of everything the filters match.
func (s *Postgres) ListSales(ctx context.Context, facilityID string, q domain.SaleQuery) ([]domain.SaleRow, domain.SaleTotals, error) {
	args := []any{facilityID}
	var where []string
	add := func(cond string, v any) {
		args = append(args, v)
		where = append(where, strings.ReplaceAll(cond, "?", "$"+strconv.Itoa(len(args))))
	}
	if q.From != "" {
		add("day >= ?::date", q.From)
	}
	if q.To != "" {
		add("day <= ?::date", q.To)
	}
	if q.Source != "" {
		add("source = ?", q.Source)
	}
	if q.Method != "" {
		add("method = ?", q.Method)
	}
	if q.State != "" {
		add("state = ?", q.State)
	}
	if q.Q != "" {
		args = append(args, "%"+strings.ToLower(likeEscape(q.Q))+"%")
		n := "$" + strconv.Itoa(len(args))
		where = append(where, "(lower(number) LIKE "+n+` ESCAPE '\' OR lower(customer) LIKE `+n+` ESCAPE '\' OR lower(rx_number) LIKE `+n+` ESCAPE '\')`)
	}
	filter := ""
	if len(where) > 0 {
		filter = " WHERE " + strings.Join(where, " AND ")
	}
	var tot domain.SaleTotals
	if err := s.pool.QueryRow(ctx, saleBase+`SELECT count(*), COALESCE(sum(total), 0), COALESCE(sum(refunded), 0) FROM base`+filter, args...).Scan(&tot.Count, &tot.Gross, &tot.Refunds); err != nil {
		return nil, tot, fmt.Errorf("sale totals: %w", err)
	}
	page := filter
	if !q.CursorAt.IsZero() {
		args = append(args, q.CursorAt, q.CursorID)
		cond := "(at, id) < ($" + strconv.Itoa(len(args)-1) + "::timestamptz, $" + strconv.Itoa(len(args)) + "::uuid)"
		if page == "" {
			page = " WHERE " + cond
		} else {
			page += " AND " + cond
		}
	}
	rows, err := s.pool.Query(ctx, saleBase+`SELECT id::text, number, source, rx_number, customer, method, at, total, value, refunded, state, served_by FROM base`+page+
		` ORDER BY at DESC, id DESC LIMIT `+strconv.Itoa(q.Limit+1), args...)
	if err != nil {
		return nil, tot, fmt.Errorf("list sales: %w", err)
	}
	defer rows.Close()
	out := []domain.SaleRow{}
	for rows.Next() {
		var r domain.SaleRow
		if err := rows.Scan(&r.ID, &r.Number, &r.Source, &r.RxNumber, &r.Customer, &r.Method, &r.At, &r.Total, &r.Value, &r.Refunded, &r.State, &r.ServedBy); err != nil {
			return nil, tot, err
		}
		r.At = r.At.UTC()
		out = append(out, r)
	}
	return out, tot, rows.Err()
}
