package store

import (
	"context"
	"fmt"
	"sort"

	"github.com/jackc/pgx/v5"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
)

var _ domain.ClinicUseStore = (*Postgres)(nil)

// DeductUse takes one product FEFO (expired and held batches never count) and writes a `dispense` movement per batch with the reason and,
// for a controlled product, the witness. On a shortage nothing changes. It joins the transaction in ctx when there is one.
func (s *Postgres) DeductUse(ctx context.Context, facilityID, userID string, in domain.UseInput) ([]domain.Allocation, error) {
	line := domain.Line{ProductID: in.ProductID, Name: in.Name, Qty: in.Qty}
	if err := checkLines([]domain.Line{line}); err != nil {
		return nil, err
	}
	var allocs []domain.Allocation
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		stock, err := loadForPlan(ctx, tx, facilityID, []string{in.ProductID}, true)
		if err != nil {
			return err
		}
		var short []domain.Shortage
		allocs, short = plan(stock, []domain.Line{line}, in.Today)
		if len(short) > 0 {
			return &domain.ShortageError{Items: short}
		}
		for _, a := range allocs {
			tag, err := tx.Exec(ctx, `UPDATE batches SET qty = qty - $3, updated_at = now() WHERE facility_id = $1::uuid AND id = $2::uuid AND qty >= $3`, facilityID, a.BatchID, a.Qty)
			if err != nil {
				return fmt.Errorf("deduct batch: %w", err)
			}
			if tag.RowsAffected() != 1 {
				return &domain.ShortageError{Items: []domain.Shortage{{ProductID: a.ProductID, Name: in.Name, Need: in.Qty}}}
			}
			if _, err := insertMovement(ctx, tx, facilityID, userID, newMovement{productID: a.ProductID, batchID: a.BatchID, batchNo: a.BatchNo, typ: domain.MoveDispense,
				qty: -a.Qty, reason: in.Reason, ref: in.Ref, cost: a.UnitCost, witnessID: in.WitnessID}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return allocs, nil
}

// RestoreUse adds quantities back to the batches they came from and writes a `return` movement per batch. A batch that has since run to
// zero is incremented (the row is never recreated), and a batch on hold stays on hold. It joins the transaction in ctx when there is one.
func (s *Postgres) RestoreUse(ctx context.Context, facilityID, userID, ref, reason, witnessID string, items []domain.UseReturn) error {
	return s.inTx(ctx, func(tx pgx.Tx) error {
		sorted := append([]domain.UseReturn(nil), items...)
		sort.Slice(sorted, func(i, j int) bool { return sorted[i].BatchID < sorted[j].BatchID })
		for _, it := range sorted {
			if it.Qty < 1 {
				return &domain.ValidationError{Fields: map[string]string{"qty": "minimal 1"}}
			}
			b, err := lockBatch(ctx, tx, facilityID, it.BatchID)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE batches SET qty = qty + $3, updated_at = now() WHERE facility_id = $1::uuid AND id = $2::uuid`, facilityID, b.id, it.Qty); err != nil {
				return fmt.Errorf("restore batch: %w", err)
			}
			cost := it.UnitCost
			if cost == nil {
				cost = b.cost
			}
			if _, err := insertMovement(ctx, tx, facilityID, userID, newMovement{productID: b.productID, batchID: b.id, batchNo: b.batchNo, typ: domain.MoveReturn,
				qty: it.Qty, reason: reason, ref: ref, cost: cost, witnessID: witnessID}); err != nil {
				return err
			}
		}
		return nil
	})
}
