package service

import (
	"context"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
)

// The methods below are for the inpatient module (ward medication). The caller has authorised the nurse or doctor itself, so there is no
// role check and no audit row here: the ward audits its own action. Both filter by the facility; a ward is served by the clinic's own
// pharmacy stock (same facility id).

// WardProduct reads a catalogue product of the facility (domain.ErrProductNotFound when it does not exist).
func (s *Service) WardProduct(ctx context.Context, facilityID, id string) (domain.Product, error) {
	if !uuidRe.MatchString(id) {
		return domain.Product{}, domain.ErrProductNotFound
	}
	return s.store.GetProduct(ctx, facilityID, id, s.today())
}

// WardDeduct takes qty of one product FEFO for a ward dose, writing a `dispense` movement per batch. When the context carries a
// transaction (platform/db.WithTx) the deduction joins it and the transaction's owner commits. A shortage is a *domain.ShortageError
// and nothing changes.
func (s *Service) WardDeduct(ctx context.Context, facilityID, userID string, productID, name string, qty int, ref, reason, witnessID string) ([]domain.Allocation, error) {
	return s.store.Deduct(ctx, facilityID, userID, domain.DeductInput{Type: domain.MoveDispense, Ref: ref, Reason: reason, WitnessID: witnessID,
		Lines: []domain.Line{{ProductID: productID, Name: name, Qty: qty}}, Today: s.today()})
}
