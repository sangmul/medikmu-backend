package service_test

import (
	"context"
	"errors"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	"github.com/sangmul/medikmu-backend/internal/pharmacy/service"
	"github.com/sangmul/medikmu-backend/internal/pharmacy/store"
)

func TestSaleReturns(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	cet := f.product("Cetirizine syrup", func(in *service.ProductInput) { in.Price = 32000 })
	ors := f.product("Oral rehydration salts", func(in *service.ProductInput) { in.Price = 3500 })
	f.receive(cet, "CS-1", "2027-04-30", 2, ptr(int64(20000)))
	f.receive(cet, "CS-2", "2028-04-30", 5, ptr(int64(21000)))
	f.receive(ors, "OR-1", "2027-04-30", 3, ptr(int64(2000)))
	sale, err := f.svc.CreateCounterSale(ctx, f.ph, service.CounterInput{Method: "qris", Cart: []service.CartLine{{ProductID: cet.ID, Qty: 3}, {ProductID: ors.ID, Qty: 3}}})
	if err != nil {
		t.Fatal(err)
	}
	// 3 cetirizine: 2 from CS-1 (emptied), 1 from CS-2; all 3 sachets from OR-1 (emptied)
	if f.stockOf(cet.ID) != 4 || f.stockOf(ors.ID) != 0 || sale.Total != 3*32000+3*3500 {
		t.Fatalf("setup: %d %d %+v", f.stockOf(cet.ID), f.stockOf(ors.ID), sale)
	}
	ret := func(who string, mut func(*service.ReturnIn)) (service.ReturnResult, error) {
		in := service.ReturnIn{Reason: "wrong_medicine", Restock: true, Items: []domain.ReturnLine{{ProductID: cet.ID, Qty: 1}}}
		if mut != nil {
			mut(&in)
		}
		p := f.ph
		if who == "staff" {
			p = f.st
		} else if who == "other" {
			p = f.other
		}
		return f.svc.CreateReturn(ctx, p, sale.ID, in)
	}

	// roles and isolation
	if _, err := ret("staff", nil); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("staff returns: %v", err)
	}
	if _, err := ret("other", nil); !errors.Is(err, domain.ErrSaleNotFound) {
		t.Errorf("another facility: %v", err)
	}
	// refusals
	var ex *domain.ExceedsReturnableError
	if _, err := ret("ph", func(in *service.ReturnIn) { in.Items[0].Qty = 4 }); !errors.As(err, &ex) || ex.Max != 3 || ex.ProductID != cet.ID {
		t.Errorf("exceeds: %v", err)
	}
	if _, err := ret("ph", func(in *service.ReturnIn) { in.Items[0].Qty = 0 }); !errors.Is(err, domain.ErrNothingToReturn) {
		t.Errorf("nothing: %v", err)
	}
	if _, err := ret("ph", func(in *service.ReturnIn) { in.Items[0].ProductID = "0192b000-0000-7000-8000-0000000000ff" }); !errors.Is(err, domain.ErrItemNotOnSale) {
		t.Errorf("not on sale: %v", err)
	}
	var ve *domain.ValidationError
	if _, err := ret("ph", func(in *service.ReturnIn) { in.Reason = "x" }); !errors.As(err, &ve) {
		t.Errorf("reason: %v", err)
	}
	if f.stockOf(cet.ID) != 4 {
		t.Fatalf("refusals moved stock")
	}

	// a partial return: newest allocation first (the CS-2 unit), restocked, refund at the sale price
	r1, err := ret("ph", nil)
	if err != nil {
		t.Fatal(err)
	}
	if r1.Return.Amount != 32000 || r1.Return.Cost != 21000 || r1.Return.Reason != "Wrong medicine" || !r1.Return.Restock || r1.Sale.State != "partly_returned" || r1.Sale.Refunded != 32000 ||
		len(r1.Return.Items) != 1 || r1.Return.ByName == "" {
		t.Fatalf("return 1: %+v", r1)
	}
	if f.stockOf(cet.ID) != 5 {
		t.Fatalf("restocked stock %d", f.stockOf(cet.ID))
	}
	var onCS2 int
	_ = f.env.Pool.QueryRow(ctx, `SELECT qty FROM batches WHERE batch_no = 'CS-2'`).Scan(&onCS2)
	if onCS2 != 5 {
		t.Errorf("the unit went back to its own batch: CS-2 holds %d", onCS2)
	}

	// returning the rest without restock: the units are a loss, stock does not move, cost is 0
	r2, err := ret("ph", func(in *service.ReturnIn) { in.Items[0].Qty = 2; in.Restock = false; in.Reason = "Chewed by the dog" })
	if err != nil || r2.Return.Cost != 0 || r2.Return.Amount != 64000 || r2.Sale.State != "partly_returned" || f.stockOf(cet.ID) != 5 {
		t.Fatalf("return 2: %+v %v stock %d", r2, err, f.stockOf(cet.ID))
	}
	// the sachets come back into the emptied batch; that completes the void
	r3, err := ret("admin", func(in *service.ReturnIn) { in.Items = []domain.ReturnLine{{ProductID: ors.ID, Qty: 3}} })
	if err != nil || r3.Sale.State != "returned" || r3.Return.Amount != 10500 || r3.Sale.Refunded != 32000+64000+10500 || f.stockOf(ors.ID) != 3 {
		t.Fatalf("return 3: %+v %v", r3, err)
	}
	var ret3 int
	_ = f.env.Pool.QueryRow(ctx, `SELECT count(*) FROM stock_movements WHERE type = 'return' AND ref = $1 AND reason = 'Return: Wrong medicine'`, sale.Number).Scan(&ret3)
	if ret3 != 2 {
		t.Errorf("return movements %d", ret3)
	}
	if _, err := ret("ph", nil); !errors.As(err, &ex) || ex.Max != 0 {
		t.Errorf("nothing left: %v", err)
	}
	got, err := f.svc.GetSale(ctx, f.fi, sale.ID)
	if err != nil || got.State != "returned" || len(got.Returns) != 3 || len(got.Returnable) != 0 {
		t.Fatalf("sale: %+v %v", got, err)
	}
	returned := 0
	for _, a := range got.Allocations {
		returned += a.Returned
	}
	if returned != 6 {
		t.Errorf("allocation.returned sums to %d, want 6", returned)
	}

	// a BPJS covered sale refunds nothing; a controlled restock needs a witness
	st := store.New(f.env.Pool)
	cov, _, err := st.CompleteSale(ctx, f.env.FacA, f.ph.UserID, domain.SaleInput{Source: domain.SourceCounter, Covered: true, Today: "2026-10-21", Lines: []domain.Line{{ProductID: cet.ID, Name: cet.Name, Qty: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	rc, err := f.svc.CreateReturn(ctx, f.ph, cov.ID, service.ReturnIn{Reason: "Wrong medicine", Items: []domain.ReturnLine{{ProductID: cet.ID, Qty: 1}}})
	if err != nil || rc.Return.Amount != 0 || rc.Sale.State != "returned" || rc.Sale.Refunded != 0 {
		t.Fatalf("bpjs return: %+v %v", rc, err)
	}
	cod := f.controlled("Codeine tablet", "narcotic")
	f.stockControlled(cod, "C1", 5)
	cs, _, err := st.CompleteSale(ctx, f.env.FacA, f.ph.UserID, domain.SaleInput{Source: domain.SourceCounter, Method: "qris", Today: "2026-10-21", WitnessID: f.env.Users["nurse"], Lines: []domain.Line{{ProductID: cod.ID, Name: cod.Name, Qty: 2}}})
	if err != nil {
		t.Fatal(err)
	}
	in := service.ReturnIn{Reason: "Wrong medicine", Restock: true, Items: []domain.ReturnLine{{ProductID: cod.ID, Qty: 1}}}
	if _, err := f.svc.CreateReturn(ctx, f.ph, cs.ID, in); !errors.Is(err, domain.ErrWitnessRequired) {
		t.Errorf("controlled restock without a witness: %v", err)
	}
	in.WitnessID = f.env.Users["nurse"]
	if _, err := f.svc.CreateReturn(ctx, f.ph, cs.ID, in); err != nil {
		t.Fatalf("controlled restock: %v", err)
	}
	var wit int
	_ = f.env.Pool.QueryRow(ctx, `SELECT count(*) FROM stock_movements WHERE type = 'return' AND product_id = $1::uuid AND witness_user_id = $2::uuid`, cod.ID, f.env.Users["nurse"]).Scan(&wit)
	if wit != 1 {
		t.Errorf("witnessed return movements %d", wit)
	}
	// a sale charged to a visit bill is corrected at the cashier
	vb, _, err := st.CompleteSale(ctx, f.env.FacA, f.ph.UserID, domain.SaleInput{Source: domain.SourcePrescription, Billed: true, Today: "2026-10-21", Lines: []domain.Line{{ProductID: ors.ID, Name: ors.Name, Qty: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.CreateReturn(ctx, f.ph, vb.ID, service.ReturnIn{Reason: "Wrong medicine", Items: []domain.ReturnLine{{ProductID: ors.ID, Qty: 1}}}); !errors.Is(err, domain.ErrVisitBillSaleReturn) {
		t.Errorf("visit bill sale: %v", err)
	}
}

func TestListSales(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	cet := f.product("Cetirizine syrup", func(in *service.ProductInput) { in.Price = 10000 })
	f.receive(cet, "CS-1", "2028-04-30", 50, ptr(int64(5000)))
	var ids []string
	for i, c := range []string{"Ibu Sari", "Pak Budi", "Ibu Sari", "Dewi"} {
		m := "cash"
		if i == 1 {
			m = "qris"
		}
		s, err := f.svc.CreateCounterSale(ctx, f.ph, service.CounterInput{Cart: []service.CartLine{{ProductID: cet.ID, Qty: i + 1}}, Method: m, Paid: 1000000, Customer: c})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, s.ID)
	}
	if _, err := f.svc.CreateReturn(ctx, f.ph, ids[0], service.ReturnIn{Reason: "Wrong medicine", Items: []domain.ReturnLine{{ProductID: cet.ID, Qty: 1}}}); err != nil {
		t.Fatal(err)
	}
	p, err := f.svc.ListSales(ctx, f.fi, service.SaleList{})
	if err != nil || len(p.Rows) != 4 || p.Totals.Count != 4 || p.Totals.Gross != 10000+20000+30000+40000 || p.Totals.Refunds != 10000 || p.Rows[0].ID != ids[3] {
		t.Fatalf("list: %+v %v", p, err)
	}
	if p.Rows[3].State != "returned" || p.Rows[3].Refunded != 10000 || p.Rows[3].ServedBy == "" {
		t.Errorf("row: %+v", p.Rows[3])
	}
	for _, tc := range []struct {
		name string
		in   service.SaleList
		want int
	}{
		{"by method", service.SaleList{Method: "qris"}, 1},
		{"by state", service.SaleList{State: "returned"}, 1},
		{"by state complete", service.SaleList{State: "complete"}, 3},
		{"by customer", service.SaleList{Q: "sari"}, 2},
		{"by number", service.SaleList{Q: "INV-26-00004"}, 1},
		{"like characters are literal", service.SaleList{Q: "%"}, 0},
		{"source prescription", service.SaleList{Source: "prescription"}, 0},
		{"from the future", service.SaleList{From: "2999-01-01"}, 0},
	} {
		got, err := f.svc.ListSales(ctx, f.ph, tc.in)
		if err != nil || len(got.Rows) != tc.want || got.Totals.Count != tc.want {
			t.Errorf("%s: %d rows %+v %v", tc.name, len(got.Rows), got.Totals, err)
		}
	}
	// pages: totals stay the whole set
	p1, err := f.svc.ListSales(ctx, f.fi, service.SaleList{Limit: 3})
	if err != nil || len(p1.Rows) != 3 || p1.NextCursor == "" || p1.Totals.Count != 4 {
		t.Fatalf("page 1: %+v %v", p1, err)
	}
	p2, err := f.svc.ListSales(ctx, f.fi, service.SaleList{Limit: 3, Cursor: p1.NextCursor})
	if err != nil || len(p2.Rows) != 1 || p2.NextCursor != "" || p2.Rows[0].ID != ids[0] {
		t.Fatalf("page 2: %+v %v", p2, err)
	}
	var ve *domain.ValidationError
	for _, bad := range []service.SaleList{{Source: "x"}, {Method: "x"}, {State: "x"}, {From: "yesterday"}, {Limit: 101}, {Cursor: "garbage"}} {
		if _, err := f.svc.ListSales(ctx, f.fi, bad); !errors.As(err, &ve) {
			t.Errorf("%+v: %v", bad, err)
		}
	}
	if _, err := f.svc.ListSales(ctx, f.other, service.SaleList{}); err != nil {
		t.Errorf("other facility list: %v", err)
	} else if o, _ := f.svc.ListSales(ctx, f.other, service.SaleList{}); len(o.Rows) != 0 {
		t.Errorf("another facility sees %d sales", len(o.Rows))
	}
}
