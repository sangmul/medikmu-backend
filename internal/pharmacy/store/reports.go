package store

import (
	"context"
	"fmt"
	"sort"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
)

const jakartaDay = `(%s AT TIME ZONE 'Asia/Jakarta')::date`

// Summary computes the report with aggregates. Sales count on the day they were rung up, refunds on the day the money went back.
func (s *Postgres) Summary(ctx context.Context, facilityID, from, to string) (domain.Report, error) {
	r := domain.Report{From: from, To: to, ByDay: []domain.DayAmount{}, ByMethod: []domain.MethodAmount{}, Top: []domain.TopProduct{}}
	var rxGross, counterGross, saleCost int64
	if err := s.pool.QueryRow(ctx, `SELECT count(*), COALESCE(sum(total), 0), COALESCE(sum(cost), 0), COALESCE(bool_or(NOT cost_known), false),
		COALESCE(sum(value) FILTER (WHERE bpjs_covered), 0), COALESCE(sum(total) FILTER (WHERE source = 'prescription'), 0), COALESCE(sum(total) FILTER (WHERE source = 'counter'), 0)
		FROM sales WHERE facility_id = $1::uuid AND `+fmt.Sprintf(jakartaDay, "at")+` BETWEEN $2::date AND $3::date`, facilityID, from, to).
		Scan(&r.Count, &r.Gross, &saleCost, &r.CostMissing, &r.BPJSClaim, &rxGross, &counterGross); err != nil {
		return r, fmt.Errorf("summary sales: %w", err)
	}
	var retCost, rxRefund, counterRefund int64
	if err := s.pool.QueryRow(ctx, `SELECT COALESCE(sum(r.amount), 0), COALESCE(sum(r.cost), 0), COALESCE(sum(r.amount) FILTER (WHERE s.source = 'prescription'), 0), COALESCE(sum(r.amount) FILTER (WHERE s.source = 'counter'), 0)
		FROM sale_returns r JOIN sales s ON s.id = r.sale_id WHERE r.facility_id = $1::uuid AND `+fmt.Sprintf(jakartaDay, "r.at")+` BETWEEN $2::date AND $3::date`, facilityID, from, to).
		Scan(&r.Refunds, &retCost, &rxRefund, &counterRefund); err != nil {
		return r, fmt.Errorf("summary returns: %w", err)
	}
	r.Revenue = r.Gross - r.Refunds
	if r.Count > 0 {
		r.Average = (r.Gross + int64(r.Count)/2) / int64(r.Count)
	}
	r.COGS = saleCost - retCost
	base := r.Revenue + r.BPJSClaim
	r.GrossProfit = base - r.COGS
	if base != 0 {
		m := float64(r.GrossProfit) / float64(base)
		m = float64(int64(m*10000+sign(m)*0.5)) / 10000
		r.Margin = &m
	}
	r.RxRevenue, r.CounterRevenue = rxGross-rxRefund, counterGross-counterRefund

	// losses: write-offs and negative adjustments
	var unknown int
	if err := s.pool.QueryRow(ctx, `SELECT COALESCE(sum(-qty * unit_cost), 0), count(*) FILTER (WHERE unit_cost IS NULL)
		FROM stock_movements WHERE facility_id = $1::uuid AND (type = 'writeoff' OR (type = 'adjust' AND qty < 0)) AND `+fmt.Sprintf(jakartaDay, "at")+` BETWEEN $2::date AND $3::date`, facilityID, from, to).
		Scan(&r.Losses, &unknown); err != nil {
		return r, fmt.Errorf("summary losses: %w", err)
	}
	r.LossesUnknown = unknown > 0

	// units and the days
	var sold, back int
	if err := s.pool.QueryRow(ctx, `SELECT COALESCE(sum(i.qty), 0) FROM sale_items i JOIN sales s ON s.id = i.sale_id
		WHERE s.facility_id = $1::uuid AND `+fmt.Sprintf(jakartaDay, "s.at")+` BETWEEN $2::date AND $3::date`, facilityID, from, to).Scan(&sold); err != nil {
		return r, fmt.Errorf("summary units: %w", err)
	}
	if err := s.pool.QueryRow(ctx, `SELECT COALESCE(sum(i.qty), 0) FROM sale_return_items i JOIN sale_returns r ON r.id = i.return_id
		WHERE r.facility_id = $1::uuid AND `+fmt.Sprintf(jakartaDay, "r.at")+` BETWEEN $2::date AND $3::date`, facilityID, from, to).Scan(&back); err != nil {
		return r, fmt.Errorf("summary returned units: %w", err)
	}
	r.Units = sold - back
	days := map[string]int64{}
	if err := s.sumInto(ctx, days, `SELECT to_char(`+fmt.Sprintf(jakartaDay, "at")+`, 'YYYY-MM-DD'), sum(total) FROM sales WHERE facility_id = $1::uuid AND `+fmt.Sprintf(jakartaDay, "at")+` BETWEEN $2::date AND $3::date GROUP BY 1`, 1, facilityID, from, to); err != nil {
		return r, err
	}
	if err := s.sumInto(ctx, days, `SELECT to_char(`+fmt.Sprintf(jakartaDay, "at")+`, 'YYYY-MM-DD'), sum(amount) FROM sale_returns WHERE facility_id = $1::uuid AND `+fmt.Sprintf(jakartaDay, "at")+` BETWEEN $2::date AND $3::date GROUP BY 1`, -1, facilityID, from, to); err != nil {
		return r, err
	}
	for d, a := range days {
		r.ByDay = append(r.ByDay, domain.DayAmount{Date: d, Amount: a})
	}
	sort.Slice(r.ByDay, func(i, j int) bool { return r.ByDay[i].Date < r.ByDay[j].Date })

	// methods: BPJS excluded, a refund comes off the sale's own method
	methods := map[string]int64{}
	if err := s.sumInto(ctx, methods, `SELECT method, sum(total) FROM sales WHERE facility_id = $1::uuid AND method <> 'bpjs' AND `+fmt.Sprintf(jakartaDay, "at")+` BETWEEN $2::date AND $3::date GROUP BY 1`, 1, facilityID, from, to); err != nil {
		return r, err
	}
	if err := s.sumInto(ctx, methods, `SELECT s.method, sum(r.amount) FROM sale_returns r JOIN sales s ON s.id = r.sale_id WHERE r.facility_id = $1::uuid AND s.method <> 'bpjs' AND `+fmt.Sprintf(jakartaDay, "r.at")+` BETWEEN $2::date AND $3::date GROUP BY 1`, -1, facilityID, from, to); err != nil {
		return r, err
	}
	for m, a := range methods {
		if a != 0 {
			r.ByMethod = append(r.ByMethod, domain.MethodAmount{Method: m, Amount: a})
		}
	}
	sort.Slice(r.ByMethod, func(i, j int) bool {
		if r.ByMethod[i].Amount != r.ByMethod[j].Amount {
			return r.ByMethod[i].Amount > r.ByMethod[j].Amount
		}
		return r.ByMethod[i].Method < r.ByMethod[j].Method
	})

	// top products after returns
	type agg struct {
		name, strength string
		units          int
		amount         int64
	}
	tops := map[string]*agg{}
	rows, err := s.pool.Query(ctx, `SELECT i.product_id::text, max(i.name), max(i.strength), sum(i.qty)::int, sum(i.qty * i.unit_price) FROM sale_items i JOIN sales s ON s.id = i.sale_id
		WHERE s.facility_id = $1::uuid AND `+fmt.Sprintf(jakartaDay, "s.at")+` BETWEEN $2::date AND $3::date GROUP BY 1`, facilityID, from, to)
	if err != nil {
		return r, fmt.Errorf("summary top: %w", err)
	}
	for rows.Next() {
		var id string
		a := &agg{}
		if err := rows.Scan(&id, &a.name, &a.strength, &a.units, &a.amount); err != nil {
			rows.Close()
			return r, err
		}
		tops[id] = a
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return r, err
	}
	rows, err = s.pool.Query(ctx, `SELECT i.product_id::text, sum(i.qty)::int, sum(i.amount) FROM sale_return_items i JOIN sale_returns r ON r.id = i.return_id
		WHERE r.facility_id = $1::uuid AND `+fmt.Sprintf(jakartaDay, "r.at")+` BETWEEN $2::date AND $3::date GROUP BY 1`, facilityID, from, to)
	if err != nil {
		return r, fmt.Errorf("summary top returns: %w", err)
	}
	for rows.Next() {
		var id string
		var u int
		var a int64
		if err := rows.Scan(&id, &u, &a); err != nil {
			rows.Close()
			return r, err
		}
		if t, ok := tops[id]; ok {
			t.units -= u
			t.amount -= a
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return r, err
	}
	for id, a := range tops {
		if a.units > 0 {
			r.Top = append(r.Top, domain.TopProduct{ProductID: id, Name: a.name, Strength: a.strength, Units: a.units, Amount: a.amount})
		}
	}
	sort.Slice(r.Top, func(i, j int) bool {
		if r.Top[i].Amount != r.Top[j].Amount {
			return r.Top[i].Amount > r.Top[j].Amount
		}
		return r.Top[i].Name < r.Top[j].Name
	})
	if len(r.Top) > domain.TopProducts {
		r.Top = r.Top[:domain.TopProducts]
	}
	return r, nil
}

func sign(f float64) float64 {
	if f < 0 {
		return -1
	}
	return 1
}

// sumInto adds sign * the second column into dst, keyed by the first.
func (s *Postgres) sumInto(ctx context.Context, dst map[string]int64, sql string, sg int64, args ...any) error {
	rows, err := s.pool.Query(ctx, sql, args...)
	if err != nil {
		return fmt.Errorf("report aggregate: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		var v int64
		if err := rows.Scan(&k, &v); err != nil {
			return err
		}
		dst[k] += sg * v
	}
	return rows.Err()
}

// ExpiryRisk lists batches with stock that are expired or expire within the window, soonest first.
func (s *Postgres) ExpiryRisk(ctx context.Context, facilityID, today string, withinDays, limit int, afterExpiry, afterID string) ([]domain.ExpiryRow, domain.ExpiryTotals, error) {
	var tot domain.ExpiryTotals
	if err := s.pool.QueryRow(ctx, `SELECT COALESCE(sum(b.qty * p.price) FILTER (WHERE b.expiry < $2::date), 0), COALESCE(sum(b.qty * p.price) FILTER (WHERE b.expiry >= $2::date), 0)
		FROM batches b JOIN products p ON p.id = b.product_id WHERE b.facility_id = $1::uuid AND b.qty > 0 AND b.expiry <= $2::date + $3::int`, facilityID, today, withinDays).
		Scan(&tot.ExpiredValue, &tot.ExpiringValue); err != nil {
		return nil, tot, fmt.Errorf("expiry totals: %w", err)
	}
	q := `SELECT p.id::text, p.name, p.strength, b.id::text, b.batch_no, b.expiry::text, (b.expiry - $2::date), b.qty, b.qty * p.price, b.qty * b.unit_cost, b.expiry < $2::date
		FROM batches b JOIN products p ON p.id = b.product_id WHERE b.facility_id = $1::uuid AND b.qty > 0 AND b.expiry <= $2::date + $3::int`
	args := []any{facilityID, today, withinDays}
	if afterID != "" {
		q += ` AND (b.expiry, b.id) > ($4::date, $5::uuid)`
		args = append(args, afterExpiry, afterID)
	}
	rows, err := s.pool.Query(ctx, q+` ORDER BY b.expiry, b.id LIMIT `+fmt.Sprint(limit+1), args...)
	if err != nil {
		return nil, tot, fmt.Errorf("expiry risk: %w", err)
	}
	defer rows.Close()
	out := []domain.ExpiryRow{}
	for rows.Next() {
		var e domain.ExpiryRow
		if err := rows.Scan(&e.ProductID, &e.Name, &e.Strength, &e.BatchID, &e.BatchNo, &e.Expiry, &e.Days, &e.Qty, &e.Value, &e.ValueAtCost, &e.Expired); err != nil {
			return nil, tot, err
		}
		out = append(out, e)
	}
	return out, tot, rows.Err()
}

// Valuation values the sellable stock (not expired, not quarantined) at cost and at selling price.
func (s *Postgres) Valuation(ctx context.Context, facilityID, today string) (domain.Valuation, error) {
	v := domain.Valuation{ByGroup: []domain.GroupValue{}}
	rows, err := s.pool.Query(ctx, `SELECT p.grp, COALESCE(sum(b.qty * b.unit_cost), 0), COALESCE(sum(b.qty * p.price), 0), count(*) FILTER (WHERE b.unit_cost IS NULL)
		FROM batches b JOIN products p ON p.id = b.product_id WHERE b.facility_id = $1::uuid AND b.qty > 0 AND b.expiry >= $2::date AND b.quarantined_at IS NULL GROUP BY p.grp ORDER BY p.grp`, facilityID, today)
	if err != nil {
		return v, fmt.Errorf("valuation: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var g domain.GroupValue
		var unknown int
		if err := rows.Scan(&g.Group, &g.AtCost, &g.AtPrice, &unknown); err != nil {
			return v, err
		}
		v.AtCost += g.AtCost
		v.AtPrice += g.AtPrice
		v.CostUnknown = v.CostUnknown || unknown > 0
		v.ByGroup = append(v.ByGroup, g)
	}
	return v, rows.Err()
}

// SalesLines streams the sold lines and fees of the range, oldest first.
func (s *Postgres) SalesLines(ctx context.Context, facilityID, from, to string, limit int, fn func(domain.SaleLineRow) error) error {
	rows, err := s.pool.Query(ctx, `
		SELECT s.number, s.source, COALESCE(s.rx_number, ''), s.customer, s.method, s.at, s.bpjs_covered, COALESCE(s.billing_note, ''), COALESCE(u.full_name, ''),
		       l.name, l.strength, l.qty, l.unit_price, l.qty * l.unit_price, l.returned
		FROM sales s LEFT JOIN users u ON u.id = s.served_by
		JOIN LATERAL (
			SELECT i.name, i.strength, i.qty, i.unit_price, i.position AS pos,
			       COALESCE((SELECT sum(ri.qty) FROM sale_return_items ri JOIN sale_returns r ON r.id = ri.return_id WHERE r.sale_id = s.id AND ri.product_id = i.product_id), 0)::int AS returned
			FROM sale_items i WHERE i.sale_id = s.id
			UNION ALL
			SELECT f.label, '', 1, f.amount, 1000 + f.position, 0 FROM sale_fees f WHERE f.sale_id = s.id
		) l ON true
		WHERE s.facility_id = $1::uuid AND `+fmt.Sprintf(jakartaDay, "s.at")+` BETWEEN $2::date AND $3::date
		ORDER BY s.at, s.id, l.pos LIMIT `+fmt.Sprint(limit), facilityID, from, to)
	if err != nil {
		return fmt.Errorf("sales lines: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var x domain.SaleLineRow
		if err := rows.Scan(&x.Number, &x.Source, &x.RxNumber, &x.Customer, &x.Method, &x.At, &x.BPJS, &x.BillingNote, &x.ServedBy, &x.Medicine, &x.Strength, &x.Qty, &x.UnitPrice, &x.LineTotal, &x.Returned); err != nil {
			return err
		}
		if err := fn(x); err != nil {
			return err
		}
	}
	return rows.Err()
}
