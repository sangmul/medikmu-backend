package service_test

import (
	"context"
	"errors"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	"github.com/sangmul/medikmu-backend/internal/pharmacy/service"
	"github.com/sangmul/medikmu-backend/internal/pharmacy/store"
)

// The sale and the stock go together: these run the store's CompleteSale, the part of the hand-over that does not need a prescription.
func TestCompleteSale(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	st := store.New(f.env.Pool)
	para := f.product("Paracetamol syrup", func(in *service.ProductInput) { in.Price = 28000 })
	cod := f.controlled("Codeine tablet", "narcotic")
	cod2, err := f.svc.UpdateProduct(ctx, f.ph, cod.ID, service.ProductInput{Name: cod.Name, Group: cod.Group, Unit: cod.Unit, Price: 9000, Controlled: true, ControlledKind: "narcotic", RxOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.ReceiveStock(ctx, f.ph, service.ReceiveInput{ProductID: para.ID, BatchNo: "P1", Expiry: "2028-01-31", Qty: 5, UnitCost: ptr(int64(17000))}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.ReceiveStock(ctx, f.ph, service.ReceiveInput{ProductID: para.ID, BatchNo: "P2", Expiry: "2029-01-31", Qty: 5}); err != nil { // no cost known
		t.Fatal(err)
	}
	f.stockControlled(cod2, "C1", 10)
	qty := func(id string) int {
		var n int
		if err := f.env.Pool.QueryRow(ctx, `SELECT COALESCE(sum(qty),0)::int FROM batches WHERE product_id = $1::uuid`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	in := func(mut func(*domain.SaleInput)) domain.SaleInput {
		si := domain.SaleInput{Source: domain.SourceCounter, RxNumber: "RX-26-1", Customer: "Aisyah", Method: "cash", Paid: 100000, Today: "2026-10-21",
			Lines: []domain.Line{{ProductID: para.ID, Name: para.Name, Qty: 2}}, Fees: []domain.SaleFee{{Label: "Racikan", Amount: 15000}}}
		if mut != nil {
			mut(&si)
		}
		return si
	}

	// money, number, FEFO, cost
	sale, created, err := st.CompleteSale(ctx, f.env.FacA, f.ph.UserID, in(nil))
	if err != nil || !created || sale.Number != "INV-26-00001" || sale.Value != 71000 || sale.Total != 71000 || sale.Change != 29000 || !sale.CostKnown || sale.Cost != 34000 ||
		len(sale.Allocations) != 1 || sale.Allocations[0].BatchNo != "P1" || len(sale.Items) != 1 || sale.Items[0].UnitPrice != 28000 || len(sale.Fees) != 1 || sale.ServedByName == "" {
		t.Fatalf("sale: %+v %v", sale, err)
	}
	// a batch without cost makes the cost unknown: 3 left in P1, take 5 (3 from P1, 2 from P2)
	sale2, _, err := st.CompleteSale(ctx, f.env.FacA, f.ph.UserID, in(func(s *domain.SaleInput) { s.Lines[0].Qty = 5; s.Method = "qris"; s.Fees = nil }))
	if err != nil || sale2.Number != "INV-26-00002" || sale2.CostKnown || sale2.Cost != 3*17000 || len(sale2.Allocations) != 2 || sale2.Paid != 140000 {
		t.Fatalf("sale 2: %+v %v", sale2, err)
	}
	if qty(para.ID) != 3 {
		t.Fatalf("stock %d", qty(para.ID))
	}

	// failures leave nothing: a shortage, cash short after the deduction, the visit bill hook failing
	before := qty(para.ID)
	if _, _, err := st.CompleteSale(ctx, f.env.FacA, f.ph.UserID, in(func(s *domain.SaleInput) { s.Lines[0].Qty = 4; s.Paid = 500000 })); !errors.Is(err, domain.ErrInsufficientStock) {
		t.Errorf("shortage: %v", err)
	}
	if _, _, err := st.CompleteSale(ctx, f.env.FacA, f.ph.UserID, in(func(s *domain.SaleInput) { s.Paid = 10 })); !errors.Is(err, domain.ErrCashLessThanTotal) {
		t.Errorf("cash short: %v", err)
	}
	billed := in(func(s *domain.SaleInput) {
		s.Billed = true
		s.OnNumber = func(context.Context, string, int64) (string, error) { return "", domain.ErrVisitBillPaid }
	})
	if _, _, err := st.CompleteSale(ctx, f.env.FacA, f.ph.UserID, billed); !errors.Is(err, domain.ErrVisitBillPaid) {
		t.Errorf("paid bill: %v", err)
	}
	var sales int
	_ = f.env.Pool.QueryRow(ctx, `SELECT count(*) FROM sales`).Scan(&sales)
	if qty(para.ID) != before || sales != 2 {
		t.Errorf("failures changed state: stock %d sales %d", qty(para.ID), sales)
	}
	// the numbers do not skip over failed attempts
	billed.OnNumber = func(_ context.Context, number string, value int64) (string, error) {
		if number != "INV-26-00003" || value != 71000 {
			t.Errorf("hook got %s %d", number, value)
		}
		return "", nil
	}
	if s, _, err := st.CompleteSale(ctx, f.env.FacA, f.ph.UserID, billed); err != nil || s.Method != domain.MethodVisitBill || s.Paid != 0 || s.Total != 71000 {
		t.Fatalf("billed: %+v %v", s, err)
	}

	// BPJS: value kept, nothing to pay
	if s, _, err := st.CompleteSale(ctx, f.env.FacA, f.ph.UserID, in(func(si *domain.SaleInput) { si.Covered = true; si.Lines[0].Qty = 1 })); err != nil || s.Method != domain.MethodBPJS || s.Total != 0 || s.Value != 43000 || !s.BPJSCovered {
		t.Fatalf("bpjs: %+v %v", s, err)
	}

	// no priced line and no fee: stock only, no sale row
	if s, created, err := st.CompleteSale(ctx, f.env.FacA, f.ph.UserID, domain.SaleInput{NoSale: true, Today: "2026-10-21"}); err != nil || created || s.ID != "" {
		t.Fatalf("no sale: %+v %v", s, err)
	}

	// controlled: a witness is booked on the movement, and is required
	ctl := in(func(si *domain.SaleInput) {
		si.Lines = []domain.Line{{ProductID: cod2.ID, Name: cod2.Name, Qty: 3}}
		si.Fees = nil
	})
	if _, _, err := st.CompleteSale(ctx, f.env.FacA, f.ph.UserID, ctl); !errors.Is(err, domain.ErrWitnessRequired) {
		t.Fatalf("no witness: %v", err)
	}
	ctl.WitnessID = f.env.Users["nurse"]
	if _, _, err := st.CompleteSale(ctx, f.env.FacA, f.ph.UserID, ctl); err != nil {
		t.Fatal(err)
	}
	var wit int
	_ = f.env.Pool.QueryRow(ctx, `SELECT count(*) FROM stock_movements WHERE product_id = $1::uuid AND type = 'sale' AND witness_user_id = $2::uuid`, cod2.ID, f.env.Users["nurse"]).Scan(&wit)
	if wit != 1 || qty(cod2.ID) != 7 {
		t.Errorf("witness rows %d stock %d", wit, qty(cod2.ID))
	}

	// another facility cannot read the sale
	if _, err := st.GetSale(ctx, f.env.FacB, sale.ID); !errors.Is(err, domain.ErrSaleNotFound) {
		t.Errorf("isolation: %v", err)
	}
	// receipt roles
	if _, err := f.svc.SaleReceipt(ctx, f.fi, sale.ID); err != nil {
		t.Errorf("finance reads a receipt: %v", err)
	}
	if rc, err := f.svc.SaleReceipt(ctx, f.ph, sale.ID); err != nil || rc.Sale.Number != sale.Number {
		t.Errorf("receipt: %v", err)
	}
	if _, err := f.svc.SaleReceipt(ctx, f.other, sale.ID); !errors.Is(err, domain.ErrSaleNotFound) && !errors.Is(err, domain.ErrNotEnabled) {
		t.Errorf("another facility's receipt: %v", err)
	}
}
