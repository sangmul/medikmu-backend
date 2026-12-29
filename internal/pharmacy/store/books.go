package store

import (
	"context"
	"fmt"
	"time"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
)

// StockValuation values the live stock at batch cost. Every query filters by facility_id.
func (s *Postgres) StockValuation(ctx context.Context, facilityID, today string, warnDays int) (domain.StockValuation, error) {
	var out domain.StockValuation
	err := s.pool.QueryRow(ctx, `SELECT
			COALESCE(sum(b.qty::bigint * b.unit_cost), 0)::bigint,
			count(DISTINCT b.product_id)::int,
			count(*)::int,
			(count(*) FILTER (WHERE b.unit_cost IS NULL))::int,
			COALESCE(sum(b.qty::bigint * b.unit_cost) FILTER (WHERE b.expiry <= $2::date + $3::int), 0)::bigint,
			count(DISTINCT b.product_id) FILTER (WHERE b.expiry <= $2::date + $3::int)::int,
			(count(*) FILTER (WHERE b.expiry <= $2::date + 30))::int
		FROM batches b WHERE b.facility_id = $1::uuid AND b.qty > 0 AND b.quarantined_at IS NULL AND b.expiry >= $2::date`, facilityID, today, warnDays).
		Scan(&out.Total, &out.Products, &out.Batches, &out.WithoutCost, &out.ExpiringAmount, &out.ExpiringProducts, &out.ExpiringBatch30)
	if err != nil {
		return out, fmt.Errorf("stock valuation: %w", err)
	}
	rows, err := s.pool.Query(ctx, `SELECT p.grp, COALESCE(sum(b.qty::bigint * b.unit_cost), 0)::bigint
		FROM batches b JOIN products p ON p.id = b.product_id AND p.facility_id = b.facility_id
		WHERE b.facility_id = $1::uuid AND b.qty > 0 AND b.quarantined_at IS NULL AND b.expiry >= $2::date
		GROUP BY p.grp ORDER BY p.grp`, facilityID, today)
	if err != nil {
		return out, fmt.Errorf("stock valuation groups: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var g domain.GroupAmount
		if err := rows.Scan(&g.Group, &g.Amount); err != nil {
			return out, fmt.Errorf("scan group: %w", err)
		}
		out.ByGroup = append(out.ByGroup, g)
	}
	return out, rows.Err()
}

// CountMovements lists the adjust and writeoff movements of [from, to).
func (s *Postgres) CountMovements(ctx context.Context, facilityID string, from, to time.Time) ([]domain.CountMove, error) {
	rows, err := s.pool.Query(ctx, `SELECT m.id::text, p.name || CASE WHEN p.strength = '' THEN '' ELSE ' ' || p.strength END, m.batch_no, m.at, m.qty, m.unit_cost
		FROM stock_movements m JOIN products p ON p.id = m.product_id AND p.facility_id = m.facility_id
		WHERE m.facility_id = $1::uuid AND m.type IN ('adjust', 'writeoff') AND m.qty <> 0 AND m.at >= $2 AND m.at < $3
		ORDER BY m.at, m.id`, facilityID, from, to)
	if err != nil {
		return nil, fmt.Errorf("count movements: %w", err)
	}
	defer rows.Close()
	var out []domain.CountMove
	for rows.Next() {
		var m domain.CountMove
		if err := rows.Scan(&m.ID, &m.Product, &m.Batch, &m.At, &m.Qty, &m.UnitCost); err != nil {
			return nil, fmt.Errorf("scan count movement: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ControlledBook reports whether the facility keeps controlled products and when it last made a witnessed count in [from, to).
func (s *Postgres) ControlledBook(ctx context.Context, facilityID string, from, to time.Time) (bool, *time.Time, error) {
	var has bool
	var last *time.Time
	err := s.pool.QueryRow(ctx, `SELECT
			EXISTS (SELECT 1 FROM products WHERE facility_id = $1::uuid AND controlled),
			(SELECT max(at) FROM controlled_counts WHERE facility_id = $1::uuid AND at >= $2 AND at < $3)`, facilityID, from, to).Scan(&has, &last)
	if err != nil {
		return false, nil, fmt.Errorf("controlled book: %w", err)
	}
	return has, last, nil
}
