package main

import (
	"context"
	"encoding/json"

	pharmacydomain "github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	pharmacyservice "github.com/sangmul/medikmu-backend/internal/pharmacy/service"
	rxdomain "github.com/sangmul/medikmu-backend/internal/prescriptions/domain"
)

// rxPlanner adapts the pharmacy module's stock to the prescriptions module's StockPlanner port (#60). The pharmacy service is set by main after
// both services exist; until then a pharmacy prescription is checked without the stock side.
type rxPlanner struct{ svc *pharmacyservice.Service }

var _ rxdomain.StockPlanner = (*rxPlanner)(nil)

func (p *rxPlanner) Plan(ctx context.Context, pharmacyID string, items []rxdomain.PlanItem) (rxdomain.DispensePlan, error) {
	if p.svc == nil {
		return rxdomain.DispensePlan{}, nil
	}
	in := make([]pharmacydomain.RxItem, len(items))
	for i, it := range items {
		in[i] = pharmacydomain.RxItem{Name: it.Name, MedicineCode: it.MedicineCode, Qty: it.Qty, Compound: it.Compound}
	}
	plan, err := p.svc.PlanRx(ctx, pharmacyID, in)
	if err != nil {
		return rxdomain.DispensePlan{}, err
	}
	var out rxdomain.DispensePlan
	out.Unmatched, out.Value = plan.Unmatched, plan.Value
	for _, l := range plan.Lines {
		out.Lines = append(out.Lines, rxdomain.PlanLine{ProductID: l.ProductID, Name: l.Name, Strength: l.Strength, Unit: l.Unit, Qty: l.Qty, UnitPrice: l.UnitPrice})
	}
	for _, s := range plan.Shortages {
		out.Shortages = append(out.Shortages, rxdomain.PlanShortage{ProductID: s.ProductID, Name: s.Name, Need: s.Need, Have: s.Have})
	}
	for _, l := range plan.Lows {
		out.Lows = append(out.Lows, rxdomain.PlanLow{Name: l.Name, Sellable: l.Sellable, Min: l.Min, Qty: l.Qty})
	}
	return out, nil
}

func (p *rxPlanner) SaveChecks(ctx context.Context, pharmacyID, prescriptionID, actorID string, checks []rxdomain.RxCheck, forced string) error {
	if p.svc == nil {
		return nil
	}
	type row struct {
		ID    string `json:"id"`
		Level string `json:"level"`
		Title string `json:"title"`
	}
	rows := make([]row, len(checks)) // ids and levels only: the texts name the patient
	for i, c := range checks {
		rows[i] = row{c.ID, c.Level, c.Title}
	}
	snap, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	return p.svc.SaveRxChecks(ctx, pharmacyID, prescriptionID, actorID, snap, forced)
}
