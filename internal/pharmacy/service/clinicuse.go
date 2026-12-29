package service

import (
	"context"
	"errors"
	"strings"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// ErrClinicUseDown is a clinic-use call on a store that does not support it.
var ErrClinicUseDown = errors.New("clinic stock use unavailable")

func (s *Service) useStore() (domain.ClinicUseStore, error) {
	u, ok := s.store.(domain.ClinicUseStore)
	if !ok {
		return nil, ErrClinicUseDown
	}
	return u, nil
}

// ClinicEnabled reports whether the facility is a clinic or hospital with an in-house pharmacy. A solo doctor has none and a standalone
// pharmacy never serves an emergency room. Callers have authorized the work.
func (s *Service) ClinicEnabled(ctx context.Context, facilityID string) (bool, error) {
	kind, err := s.store.FacilityKind(ctx, facilityID)
	if err != nil {
		return false, err
	}
	return kind != "" && kind != domain.KindSoloDoctor && kind != domain.KindPharmacy, nil
}

// ClinicProduct returns an active product of the clinic pharmacy (domain.ErrProductNotFound otherwise).
func (s *Service) ClinicProduct(ctx context.Context, facilityID, id string) (domain.Product, error) {
	if !uuidRe.MatchString(id) {
		return domain.Product{}, domain.ErrProductNotFound
	}
	p, err := s.store.GetProduct(ctx, facilityID, id, s.today())
	if err != nil {
		return domain.Product{}, err
	}
	if !p.Active {
		return domain.Product{}, domain.ErrProductNotFound
	}
	return p, nil
}

// ClinicWitness checks the witness of a controlled product is another pharmacist, nurse or doctor of the facility
// (domain.ErrWitnessInvalid otherwise).
func (s *Service) ClinicWitness(ctx context.Context, facilityID, giverID, witnessID string) error {
	if witnessID == "" {
		return domain.ErrWitnessRequired
	}
	return s.checkWitness(ctx, authctx.Principal{FacilityID: facilityID, UserID: giverID}, witnessID)
}

// UseClinicStock takes qty of a product FEFO for a clinic department. It joins the caller's transaction (db.WithTx) and does not audit:
// the department audits its own action. A shortage is a *domain.ShortageError and nothing changes.
func (s *Service) UseClinicStock(ctx context.Context, facilityID, userID string, in domain.UseInput) ([]domain.Allocation, error) {
	u, err := s.useStore()
	if err != nil {
		return nil, err
	}
	in.Today = s.today()
	return u.DeductUse(ctx, facilityID, userID, in)
}

// ReturnClinicStock puts a voided use back on the batches it came from.
func (s *Service) ReturnClinicStock(ctx context.Context, facilityID, userID, ref, reason, witnessID string, items []domain.UseReturn) error {
	u, err := s.useStore()
	if err != nil {
		return err
	}
	return u.RestoreUse(ctx, facilityID, userID, ref, reason, witnessID, items)
}

// ClinicStock is the emergency drug board: the active products flagged `emergency`, by name, with sellable quantity (expired and held
// batches do not count), the nearest sellable expiry and the units sitting in expired batches.
func (s *Service) ClinicStock(ctx context.Context, facilityID string) ([]domain.ClinicStockRow, error) {
	yes := true
	today := s.today()
	soon := domain.ClinicBase(today, domain.ExpiryWarnDays)
	var products []domain.Product
	cursor := ""
	for {
		page, err := s.store.ListProducts(ctx, facilityID, domain.ProductQuery{Active: true, Emergency: &yes, Limit: 100, Cursor: cursor, Today: today})
		if err != nil {
			return nil, err
		}
		n := len(page)
		if n > 100 {
			n = 100
		}
		products = append(products, page[:n]...)
		if len(page) <= 100 {
			break
		}
		last := page[n-1]
		cursor = strings.Join([]string{strings.ToLower(last.Name), strings.ToLower(last.Strength), last.ID}, "\x00") // the store takes the decoded form
	}
	out := make([]domain.ClinicStockRow, 0, len(products))
	for _, p := range products {
		batches, err := s.store.ProductBatches(ctx, facilityID, p.ID, today)
		if err != nil {
			return nil, err
		}
		row := domain.ClinicStockRow{Product: p, NearestExpiry: p.NearestExpiry}
		for _, b := range batches {
			if b.Qty > 0 && b.Expiry < today {
				row.ExpiredQty += b.Qty
			}
		}
		row.ExpiringSoon = p.NearestExpiry != "" && p.NearestExpiry <= soon
		out = append(out, row)
	}
	return out, nil
}
