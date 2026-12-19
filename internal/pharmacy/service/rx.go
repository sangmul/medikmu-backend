package service

import (
	"context"
	"errors"
	"strings"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
)

// PlanRx matches the lines of a prescription to the pharmacy's products and plans the stock (FEFO, expired and quarantined
// batches excluded). It is the port the prescriptions module calls for a pharmacy prescription; that module has already
// authorised the caller and found the prescription addressed to this facility, so there is no role check here.
func (s *Service) PlanRx(ctx context.Context, facilityID string, items []domain.RxItem) (domain.RxPlan, error) {
	var codes, names []string
	for _, it := range items {
		if it.Compound {
			continue
		}
		if it.MedicineCode != "" {
			codes = append(codes, it.MedicineCode)
		}
		names = append(names, strings.ToLower(strings.TrimSpace(it.Name)))
	}
	var plan domain.RxPlan
	var prods []domain.Product
	if len(codes)+len(names) > 0 {
		var err error
		if prods, err = s.store.MatchProducts(ctx, facilityID, s.today(), codes, names); err != nil {
			return plan, err
		}
	}
	byCode := map[string]domain.Product{}
	byName := map[string]domain.Product{}
	for _, p := range prods {
		if p.MedicineID != "" {
			if _, ok := byCode[p.MedicineID]; !ok {
				byCode[p.MedicineID] = p
			}
		}
		if _, ok := byName[strings.ToLower(p.Name)]; !ok {
			byName[strings.ToLower(p.Name)] = p
		}
	}
	need := map[string]int{}
	var order []string
	prodOf := map[string]domain.Product{}
	for _, it := range items {
		if it.Compound {
			plan.Unmatched = append(plan.Unmatched, it.Name+" (compound, mixed by hand)")
			continue
		}
		p, ok := byCode[it.MedicineCode]
		if !ok || it.MedicineCode == "" {
			p, ok = byName[strings.ToLower(strings.TrimSpace(it.Name))]
		}
		if !ok {
			plan.Unmatched = append(plan.Unmatched, it.Name+" (not in the catalogue)")
			continue
		}
		if it.Qty == nil || *it.Qty < 1 {
			plan.Unmatched = append(plan.Unmatched, it.Name+" (no quantity to take from stock)")
			continue
		}
		if _, seen := need[p.ID]; !seen {
			order = append(order, p.ID)
		}
		need[p.ID] += *it.Qty
		prodOf[p.ID] = p
	}
	var lines []domain.Line
	for _, id := range order {
		p := prodOf[id]
		lines = append(lines, domain.Line{ProductID: id, Name: p.Name, Qty: need[id]})
		plan.Lines = append(plan.Lines, domain.RxPlanLine{ProductID: id, Name: p.Name, Strength: p.Strength, Unit: p.Unit, Qty: need[id], UnitPrice: p.Price, Controlled: p.Controlled})
		plan.Value += int64(need[id]) * p.Price
		if p.SellableQty-need[id] < p.MinStock && p.SellableQty >= need[id] {
			plan.Lows = append(plan.Lows, domain.RxLow{Name: p.Name, Sellable: p.SellableQty, Min: p.MinStock, Qty: need[id]})
		}
	}
	if len(lines) > 0 {
		_, err := s.store.Allocate(ctx, facilityID, lines, s.today())
		var short *domain.ShortageError
		if err != nil {
			if !asShortage(err, &short) {
				return plan, err
			}
			plan.Shortages = short.Items
		}
	}
	return plan, nil
}

// SaveRxChecks stores the verification snapshot (called by the prescriptions module when a pharmacist verifies).
func (s *Service) SaveRxChecks(ctx context.Context, facilityID, prescriptionID, userID string, snapshot []byte, forced string) error {
	return s.store.SaveRxChecks(ctx, facilityID, prescriptionID, userID, snapshot, forced)
}

func asShortage(err error, target **domain.ShortageError) bool { return errors.As(err, target) }
