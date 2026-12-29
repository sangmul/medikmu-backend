package service_test

import (
	"context"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	"github.com/sangmul/medikmu-backend/internal/pharmacy/service"
)

func TestPlanRx(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	para := f.product("Paracetamol syrup", func(in *service.ProductInput) {
		in.MedicineID = "PARACETAMOL_SYR_120"
		in.MinStock = 3
		in.Price = 10000
	})
	amox := f.product("Amoxicillin", func(in *service.ProductInput) { in.MinStock = 0; in.Price = 5000 })
	for _, r := range []struct {
		p   domain.Product
		qty int
		exp string
	}{{para, 5, "2028-01-31"}, {amox, 2, "2028-01-31"}} {
		if _, err := f.svc.ReceiveStock(ctx, f.ph, service.ReceiveInput{ProductID: r.p.ID, BatchNo: "B" + r.exp, Expiry: r.exp, Qty: r.qty, UnitCost: ptr(int64(1000))}); err != nil {
			t.Fatal(err)
		}
	}
	one, three, ten := 1, 3, 10
	plan, err := f.svc.PlanRx(ctx, f.ph.FacilityID, []domain.RxItem{
		{Name: "whatever the doctor typed", MedicineCode: "PARACETAMOL_SYR_120", Qty: &three}, // by code
		{Name: "amoxicillin", Qty: &ten},            // by name, only 2 on the shelf: short
		{Name: "Mystery", Qty: &one},                // not in the catalogue
		{Name: "Powder", Qty: &ten, Compound: true}, // compound
		{Name: "Paracetamol syrup"},                 // no quantity
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Lines) != 2 || plan.Lines[0].ProductID != para.ID || plan.Lines[0].Qty != 3 || plan.Value != 3*10000+10*5000 {
		t.Errorf("lines: %+v value %d", plan.Lines, plan.Value)
	}
	if len(plan.Shortages) != 1 || plan.Shortages[0].Name != "Amoxicillin" || plan.Shortages[0].Need != 10 || plan.Shortages[0].Have != 2 {
		t.Errorf("shortages: %+v", plan.Shortages)
	}
	if len(plan.Unmatched) != 3 {
		t.Errorf("unmatched: %v", plan.Unmatched)
	}
	// 5 on the shelf, taking 3 leaves 2 under the minimum of 3.
	if len(plan.Lows) != 1 || plan.Lows[0].Sellable != 5 || plan.Lows[0].Min != 3 {
		t.Errorf("lows: %+v", plan.Lows)
	}
	// another facility sees none of it
	other, err := f.svc.PlanRx(ctx, "00000000-0000-4000-8000-0000000000ff", []domain.RxItem{{Name: "Amoxicillin", Qty: &one}})
	if err != nil || len(other.Lines) != 0 || len(other.Unmatched) != 1 {
		t.Errorf("isolation: %+v %v", other, err)
	}
}
