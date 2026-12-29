package service_test

import (
	"context"
	"errors"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	"github.com/sangmul/medikmu-backend/internal/pharmacy/service"
	"github.com/sangmul/medikmu-backend/internal/pharmacy/store"
)

func (f *fixture) stockOf(id string) int {
	f.t.Helper()
	var n int
	if err := f.env.Pool.QueryRow(context.Background(), `SELECT COALESCE(sum(qty), 0)::int FROM batches WHERE product_id = $1::uuid`, id).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *fixture) receive(p domain.Product, batch, expiry string, qty int, cost *int64) {
	f.t.Helper()
	if _, err := f.svc.ReceiveStock(context.Background(), f.ph, service.ReceiveInput{ProductID: p.ID, BatchNo: batch, Expiry: expiry, Qty: qty, UnitCost: cost}); err != nil {
		f.t.Fatal(err)
	}
}

func TestCounterSale(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	cet := f.product("Cetirizine syrup", func(in *service.ProductInput) { in.Price = 32000 })
	ors := f.product("Oral rehydration salts", func(in *service.ProductInput) { in.Price = 3500; in.Unit = "sachet" })
	rx := f.product("Amoxicillin", func(in *service.ProductInput) { in.RxOnly = true })
	ctl := f.controlled("Codeine tablet", "narcotic")
	gone := f.product("Retired", nil)
	f.receive(cet, "CS-1", "2027-04-30", 1, ptr(int64(20000)))
	f.receive(cet, "CS-2", "2028-04-30", 5, ptr(int64(21000)))
	f.receive(ors, "OR-1", "2027-04-30", 10, ptr(int64(2000)))
	f.receive(rx, "RX-1", "2027-04-30", 10, nil)
	inactive := false
	if _, err := f.svc.UpdateProduct(ctx, f.ph, gone.ID, service.ProductInput{Name: gone.Name, Group: gone.Group, Unit: gone.Unit, Price: gone.Price, Active: &inactive}); err != nil {
		t.Fatal(err)
	}
	cart := func(lines ...service.CartLine) service.CounterInput {
		return service.CounterInput{Cart: lines, Method: "cash", Paid: 200000, Customer: " Ibu Sari "}
	}

	// the happy path: two lines, FEFO split across two batches, snapshot prices, change
	s, err := f.svc.CreateCounterSale(ctx, f.st, cart(service.CartLine{ProductID: cet.ID, Qty: 2}, service.CartLine{ProductID: ors.ID, Qty: 1}))
	if err != nil {
		t.Fatal(err)
	}
	if s.Source != "counter" || s.Number != "INV-26-00001" || s.Value != 67500 || s.Total != 67500 || s.Paid != 200000 || s.Change != 132500 || s.Customer != "Ibu Sari" ||
		s.RxNumber != "" || len(s.Fees) != 0 || s.State != "complete" || len(s.Allocations) != 3 || s.Cost != 1*20000+1*21000+2000 || !s.CostKnown || s.ServedByName == "" {
		t.Fatalf("sale: %+v", s)
	}
	if f.stockOf(cet.ID) != 4 || f.stockOf(ors.ID) != 9 {
		t.Fatalf("stock %d %d", f.stockOf(cet.ID), f.stockOf(ors.ID))
	}
	var mv int
	_ = f.env.Pool.QueryRow(ctx, `SELECT count(*) FROM stock_movements WHERE type = 'sale' AND ref = $1`, s.Number).Scan(&mv)
	if mv != 3 {
		t.Errorf("sale movements %d", mv)
	}

	// payment matrix
	tests := []struct {
		name    string
		in      service.CounterInput
		wantErr error
		paid    int64
		change  int64
		method  string
	}{
		{"cash exact", service.CounterInput{Method: "cash", Paid: 32000}, nil, 32000, 0, "cash"},
		{"cash over", service.CounterInput{Method: "cash", Paid: 50000}, nil, 50000, 18000, "cash"},
		{"cash under", service.CounterInput{Method: "cash", Paid: 31999}, domain.ErrCashLessThanTotal, 0, 0, ""},
		{"cash without paid", service.CounterInput{Method: "cash"}, domain.ErrCashLessThanTotal, 0, 0, ""},
		{"qris forces paid", service.CounterInput{Method: "qris", Paid: 1}, nil, 32000, 0, "qris"},
		{"debit_card is debit", service.CounterInput{Method: "debit_card"}, nil, 32000, 0, "debit"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			before := f.stockOf(cet.ID)
			tc.in.Cart = []service.CartLine{{ProductID: cet.ID, Qty: 1}}
			got, err := f.svc.CreateCounterSale(ctx, f.ad, tc.in)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) || f.stockOf(cet.ID) != before {
					t.Fatalf("err %v stock %d->%d", err, before, f.stockOf(cet.ID))
				}
				return
			}
			if err != nil || got.Paid != tc.paid || got.Change != tc.change || got.Method != tc.method || got.Total != 32000 {
				t.Fatalf("got %+v %v", got, err)
			}
		})
	}

	// refusals, each without any change
	f.receive(cet, "CS-3", "2028-06-30", 10, nil)
	before := f.stockOf(cet.ID)
	if _, err := f.svc.CreateCounterSale(ctx, f.ph, service.CounterInput{Method: "cash", Paid: 1}); !errors.Is(err, domain.ErrCartEmpty) {
		t.Errorf("empty: %v", err)
	}
	var rxe *domain.RxRequiredError
	if _, err := f.svc.CreateCounterSale(ctx, f.st, cart(service.CartLine{ProductID: cet.ID, Qty: 1}, service.CartLine{ProductID: rx.ID, Qty: 1}, service.CartLine{ProductID: ctl.ID, Qty: 1})); !errors.As(err, &rxe) || len(rxe.ProductIDs) != 2 {
		t.Errorf("rx-only: %v", err)
	}
	if _, err := f.svc.CreateCounterSale(ctx, f.ph, cart(service.CartLine{ProductID: gone.ID, Qty: 1})); !errors.Is(err, domain.ErrLineProductUnknown) {
		t.Errorf("inactive: %v", err)
	}
	if _, err := f.svc.CreateCounterSale(ctx, f.ph, cart(service.CartLine{ProductID: "0192b000-0000-7000-8000-0000000000ff", Qty: 1})); !errors.Is(err, domain.ErrLineProductUnknown) {
		t.Errorf("unknown: %v", err)
	}
	var ve *domain.ValidationError
	if _, err := f.svc.CreateCounterSale(ctx, f.ph, cart(service.CartLine{ProductID: cet.ID, Qty: 0})); !errors.As(err, &ve) {
		t.Errorf("qty 0: %v", err)
	}
	bad := cart(service.CartLine{ProductID: cet.ID, Qty: 1})
	bad.Method = "bpjs"
	if _, err := f.svc.CreateCounterSale(ctx, f.ph, bad); !errors.As(err, &ve) {
		t.Errorf("bpjs at the counter: %v", err)
	}
	if _, err := f.svc.CreateCounterSale(ctx, f.fi, cart(service.CartLine{ProductID: cet.ID, Qty: 1})); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("finance sells: %v", err)
	}
	// a shortage on the second line: the first is not taken either
	var short *domain.ShortageError
	over := cart(service.CartLine{ProductID: cet.ID, Qty: 1}, service.CartLine{ProductID: ors.ID, Qty: 50})
	over.Method = "qris"
	if _, err := f.svc.CreateCounterSale(ctx, f.ph, over); !errors.As(err, &short) || len(short.Items) != 1 {
		t.Errorf("shortage: %v", err)
	}
	if f.stockOf(cet.ID) != before {
		t.Errorf("a refused cart changed stock: %d -> %d", before, f.stockOf(cet.ID))
	}
	// a repeated product merges into one line
	m, err := f.svc.CreateCounterSale(ctx, f.ph, cart(service.CartLine{ProductID: ors.ID, Qty: 1}, service.CartLine{ProductID: ors.ID, Qty: 2}))
	if err != nil || len(m.Items) != 1 || m.Items[0].Qty != 3 {
		t.Errorf("merge: %+v %v", m, err)
	}

	// the audit row has the sale id and no patient
	n := 0
	for _, e := range f.audit.Entries {
		if e.Action == "pharmacy.sale" && e.PatientID == "" && e.ResourceID != "" {
			n++
		}
	}
	if n < 1 {
		t.Errorf("no sale audit")
	}
	_ = store.New
}
