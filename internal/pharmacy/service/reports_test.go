package service_test

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
	"github.com/sangmul/medikmu-backend/internal/pharmacy/service"
	"github.com/sangmul/medikmu-backend/internal/pharmacy/store"
)

func TestResolveRange(t *testing.T) {
	at := func(s string) *service.Service {
		now, _ := time.Parse("2006-01-02 15:04", s)
		return service.New(nil, nil, service.WithClock(func() time.Time { return now }))
	}
	tests := []struct {
		name     string
		now      string
		in       service.ReportRange
		from, to string
		err      bool
	}{
		{"default is today", "2026-10-21 03:00", service.ReportRange{}, "2026-10-21", "2026-10-21", false},
		{"week from a Wednesday", "2026-10-21 03:00", service.ReportRange{Period: "week"}, "2026-10-19", "2026-10-25", false},
		{"week on a Monday", "2026-10-19 03:00", service.ReportRange{Period: "week"}, "2026-10-19", "2026-10-25", false},
		{"week on a Sunday", "2026-10-25 03:00", service.ReportRange{Period: "week"}, "2026-10-19", "2026-10-25", false},
		{"the facility's day starts at 07:00 UTC+7: 18:00 UTC is already tomorrow", "2026-10-25 18:00", service.ReportRange{Period: "week"}, "2026-10-26", "2026-11-01", false},
		{"month", "2026-02-10 03:00", service.ReportRange{Period: "month"}, "2026-02-01", "2026-02-28", false},
		{"explicit", "2026-10-21 03:00", service.ReportRange{From: "2026-01-01", To: "2026-12-31"}, "2026-01-01", "2026-12-31", false},
		{"explicit wins over period", "2026-10-21 03:00", service.ReportRange{Period: "week", From: "2026-10-01", To: "2026-10-02"}, "2026-10-01", "2026-10-02", false},
		{"more than 366 days", "2026-10-21 03:00", service.ReportRange{From: "2025-01-01", To: "2026-12-31"}, "", "", true},
		{"reversed", "2026-10-21 03:00", service.ReportRange{From: "2026-10-02", To: "2026-10-01"}, "", "", true},
		{"half a range", "2026-10-21 03:00", service.ReportRange{From: "2026-10-02"}, "", "", true},
		{"unknown period", "2026-10-21 03:00", service.ReportRange{Period: "year"}, "", "", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			from, to, err := at(tc.now).ResolveRange(tc.in, false)
			if (err != nil) != tc.err || from != tc.from || to != tc.to {
				t.Fatalf("got %s %s %v", from, to, err)
			}
		})
	}
	if _, _, err := at("2026-10-21 03:00").ResolveRange(service.ReportRange{From: "2025-01-01", To: "2026-12-31"}, true); !errors.Is(err, domain.ErrRangeTooLarge) {
		t.Errorf("range: %v", err)
	}
	if _, _, err := at("2026-10-21 03:00").ResolveRange(service.ReportRange{}, true); err == nil {
		t.Errorf("a required range with no dates")
	}
}

func jakartaToday() string {
	return time.Now().In(time.FixedZone("WIB", 7*3600)).Format("2006-01-02")
}

func TestSummaryReport(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	st := store.New(f.env.Pool)
	p := f.product("Cetirizine syrup", func(in *service.ProductInput) { in.Price = 10000 })
	f.receive(p, "C1", "2028-04-30", 50, ptr(int64(4000)))
	q := f.product("Plaster", func(in *service.ProductInput) { in.Price = 2000; in.Group = "Supplies" })
	f.receive(q, "Q1", "2028-04-30", 20, nil) // no cost known
	today := jakartaToday()
	week := time.Now().AddDate(0, 0, -14).In(time.FixedZone("WIB", 7*3600)).Format("2006-01-02")

	sale := func(src, method string, qty int, covered bool, prod domain.Product) domain.Sale {
		s, _, err := st.CompleteSale(ctx, f.env.FacA, f.ph.UserID, domain.SaleInput{Source: src, Method: method, Paid: 1_000_000, Covered: covered, Today: "2026-10-21", Customer: "X",
			Lines: []domain.Line{{ProductID: prod.ID, Name: prod.Name, Qty: qty}}})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s1 := sale("counter", "cash", 3, false, p)
	if _, err := f.env.Pool.Exec(ctx, `UPDATE sales SET at = at - interval '10 days' WHERE id = $1::uuid`, s1.ID); err != nil { // rung up last week
		t.Fatal(err)
	}
	sale("counter", "qris", 2, false, p)
	sale("prescription", "cash", 1, true, p) // BPJS: nothing paid, value 10000 is the claim
	if _, err := f.svc.CreateReturn(ctx, f.ph, s1.ID, service.ReturnIn{Reason: "Wrong medicine", Restock: true, Items: []domain.ReturnLine{{ProductID: p.ID, Qty: 1}}}); err != nil {
		t.Fatal(err)
	}

	r, err := f.svc.Report(ctx, f.fi, service.ReportRange{From: today, To: today})
	if err != nil {
		t.Fatal(err)
	}
	// today: two sales rung up, a refund for last week's sale reduces today's takings
	if r.Count != 2 || r.Gross != 20000 || r.Refunds != 10000 || r.Revenue != 10000 || r.Average != 10000 || r.COGS != 8000+4000-4000 || r.CostMissing || r.BPJSClaim != 10000 ||
		r.GrossProfit != (10000+10000)-8000 || r.Margin == nil || *r.Margin != 0.6 || r.RxRevenue != 0 || r.CounterRevenue != 10000 || r.Units != 2 {
		t.Fatalf("today: %+v", r)
	}
	if len(r.ByDay) != 1 || r.ByDay[0].Date != today || r.ByDay[0].Amount != 10000 {
		t.Errorf("by day: %+v", r.ByDay)
	}
	if len(r.ByMethod) != 2 || r.ByMethod[0].Method != "qris" || r.ByMethod[0].Amount != 20000 || r.ByMethod[1].Method != "cash" || r.ByMethod[1].Amount != -10000 {
		t.Errorf("by method (BPJS excluded, refund off the sale's method): %+v", r.ByMethod)
	}
	if len(r.Top) != 1 || r.Top[0].Units != 2 || r.Top[0].Amount != 20000 {
		t.Errorf("top after returns: %+v", r.Top)
	}
	// the wider range sees last week's sale too
	w, err := f.svc.Report(ctx, f.ad, service.ReportRange{From: week, To: today})
	if err != nil || w.Count != 3 || w.Gross != 50000 || w.Revenue != 40000 || len(w.ByDay) != 2 || w.RxRevenue != 0 {
		t.Fatalf("wide: %+v %v", w, err)
	}
	// a sale from a batch without cost makes the cost missing; a write-off is a loss
	sale("counter", "qris", 4, false, q)
	var batch string
	_ = f.env.Pool.QueryRow(ctx, `SELECT id::text FROM batches WHERE batch_no = 'C1'`).Scan(&batch)
	if _, err := f.svc.WriteOffBatch(ctx, f.ph, batch, "Damaged", ""); err != nil {
		t.Fatal(err)
	}
	r2, err := f.svc.Report(ctx, f.ph, service.ReportRange{From: today, To: today})
	if err != nil || !r2.CostMissing || r2.Losses != 45*4000 || r2.LossesUnknown {
		t.Fatalf("after: %+v %v", r2, err)
	}
	// a day with nothing: a null margin, no division by zero
	empty, err := f.svc.Report(ctx, f.ph, service.ReportRange{From: "2020-01-01", To: "2020-01-02"})
	if err != nil || empty.Count != 0 || empty.Margin != nil || empty.Average != 0 || len(empty.ByDay) != 0 {
		t.Errorf("empty: %+v %v", empty, err)
	}
	// roles and isolation
	if _, err := f.svc.Report(ctx, f.st, service.ReportRange{}); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("staff: %v", err)
	}
	if o, err := f.svc.Report(ctx, f.other, service.ReportRange{From: today, To: today}); err != nil || o.Count != 0 || o.Gross != 0 {
		t.Errorf("another facility: %+v %v", o, err)
	}
}

func TestExpiryRiskAndValuation(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	p := f.product("Amoxicillin syrup", func(in *service.ProductInput) { in.Price = 10000 })
	g := f.product("Plaster", func(in *service.ProductInput) { in.Price = 1000; in.Group = "Supplies" })
	f.receive(p, "X", "2028-04-30", 3, ptr(int64(4000)))
	f.receive(p, "Y", "2028-05-30", 2, nil)
	f.receive(p, "Z", "2029-05-30", 5, ptr(int64(5000)))
	f.receive(g, "G", "2029-01-30", 10, ptr(int64(300)))
	today := f.now.Format("2006-01-02")
	set := func(batch, expr string) {
		if _, err := f.env.Pool.Exec(ctx, `UPDATE batches SET expiry = `+expr+` WHERE batch_no = $1`, batch); err != nil {
			t.Fatal(err)
		}
	}
	set("X", `'`+today+`'::date - 5`) // expired
	set("Y", `'`+today+`'::date + 30`)
	set("Z", `'`+today+`'::date + 200`)

	page, err := f.svc.ExpiryRisk(ctx, f.ph, 0, 1, "")
	if err != nil || len(page.Rows) != 1 || page.Rows[0].BatchNo != "X" || !page.Rows[0].Expired || page.Rows[0].Days != -5 || page.Rows[0].Value != 30000 ||
		page.Rows[0].ValueAtCost == nil || *page.Rows[0].ValueAtCost != 12000 || page.NextCursor == "" || page.Totals.ExpiredValue != 30000 || page.Totals.ExpiringValue != 20000 {
		t.Fatalf("page 1: %+v %v", page, err)
	}
	page2, err := f.svc.ExpiryRisk(ctx, f.ph, 0, 1, page.NextCursor)
	if err != nil || len(page2.Rows) != 1 || page2.Rows[0].BatchNo != "Y" || page2.Rows[0].Days != 30 || page2.Rows[0].ValueAtCost != nil || page2.NextCursor != "" {
		t.Fatalf("page 2: %+v %v", page2, err)
	}
	if wide, _ := f.svc.ExpiryRisk(ctx, f.ad, 365, 50, ""); len(wide.Rows) != 3 {
		t.Errorf("365 days: %d rows", len(wide.Rows))
	}
	var ve *domain.ValidationError
	if _, err := f.svc.ExpiryRisk(ctx, f.ph, 0, 0, "garbage"); !errors.As(err, &ve) {
		t.Errorf("cursor: %v", err)
	}
	if _, err := f.svc.ExpiryRisk(ctx, f.fi, 0, 0, ""); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("finance reads expiry risk: %v", err)
	}

	// valuation: sellable batches only (Y, Z, G); X is expired
	v, err := f.svc.StockValuation(ctx, f.fi)
	if err != nil || v.AtPrice != 2*10000+5*10000+10*1000 || v.AtCost != 5*5000+10*300 || !v.CostUnknown || len(v.ByGroup) != 2 || v.ByGroup[0].Group != "Antibiotic" || v.ByGroup[0].AtPrice != 70000 {
		t.Fatalf("valuation: %+v %v", v, err)
	}
	// a held batch is not sellable either
	if _, err := f.svc.HoldBatch(ctx, f.ph, mustBatch(t, f, "Z"), "Suspect"); err != nil {
		t.Fatal(err)
	}
	if v2, _ := f.svc.StockValuation(ctx, f.fi); v2.AtPrice != 2*10000+10*1000 {
		t.Errorf("held stock counted: %+v", v2)
	}
	if _, err := f.svc.StockValuation(ctx, f.st); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("staff: %v", err)
	}
}

func mustBatch(t *testing.T, f *fixture, no string) string {
	t.Helper()
	var id string
	if err := f.env.Pool.QueryRow(context.Background(), `SELECT id::text FROM batches WHERE batch_no = $1`, no).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestSalesCSV(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	p := f.product("Cetirizine, 5 mg \"forte\"", func(in *service.ProductInput) { in.Price = 10000; in.Strength = "=5 mg" })
	f.receive(p, "C1", "2028-04-30", 50, ptr(int64(4000)))
	today := jakartaToday()
	st := store.New(f.env.Pool)
	for _, name := range []string{"Sari, Ibu", "Pak \"Budi\"\nline two", "=HYPERLINK(\"x\")"} {
		if _, _, err := st.CompleteSale(ctx, f.env.FacA, f.ph.UserID, domain.SaleInput{Source: domain.SourcePrescription, RxNumber: "RX-1", Customer: name, Method: "cash", Paid: 1_000_000, Today: "2026-10-21",
			Fees: []domain.SaleFee{{Label: "Racikan", Amount: 15000}}, Lines: []domain.Line{{ProductID: p.ID, Name: p.Name, Qty: 2}}}); err != nil {
			t.Fatal(err)
		}
	}
	var buf bytes.Buffer
	if err := f.svc.ExportSalesCSV(ctx, f.fi, today, today, func() io.Writer { return &buf }); err != nil {
		t.Fatal(err)
	}
	rows, err := csv.NewReader(&buf).ReadAll()
	if err != nil {
		t.Fatalf("not valid RFC 4180: %v\n%s", err, buf.String())
	}
	if len(rows) != 1+3*2 || rows[0][0] != "Number" || len(rows[0]) != 15 {
		t.Fatalf("rows %d: %v", len(rows), rows[0])
	}
	if rows[1][4] != "Sari, Ibu" || rows[3][4] != "Pak \"Budi\"\nline two" || rows[5][4] != "'=HYPERLINK(\"x\")" {
		t.Errorf("customers: %q %q %q", rows[1][4], rows[3][4], rows[5][4])
	}
	if rows[1][6] != "Cetirizine, 5 mg \"forte\"" || rows[1][7] != "'=5 mg" || rows[1][8] != "2" || rows[1][10] != "20000" || rows[1][2] != "Prescription" || rows[1][5] != "cash" {
		t.Errorf("line: %q", rows[1])
	}
	if rows[2][6] != "Racikan" || rows[2][8] != "1" || rows[2][10] != "15000" {
		t.Errorf("fee row: %q", rows[2])
	}
	// the export is audited without names
	n := 0
	for _, e := range f.audit.Entries {
		if e.Action == "pharmacy.export.sales" {
			n++
			if e.Metadata["from"] != today {
				t.Errorf("audit: %+v", e)
			}
		}
	}
	if n != 1 {
		t.Errorf("export audit rows: %d", n)
	}
	// refused before anything is written
	var wrote bool
	begin := func() io.Writer { wrote = true; return io.Discard }
	if err := f.svc.ExportSalesCSV(ctx, f.st, today, today, begin); !errors.Is(err, domain.ErrForbidden) || wrote {
		t.Errorf("staff: %v", err)
	}
	if err := f.svc.ExportSalesCSV(ctx, f.ph, "2020-01-01", "2026-12-31", begin); !errors.Is(err, domain.ErrRangeTooLarge) || wrote {
		t.Errorf("range: %v", err)
	}
	var ve *domain.ValidationError
	if err := f.svc.ExportSalesCSV(ctx, f.ph, "", "", begin); !errors.As(err, &ve) || wrote {
		t.Errorf("no range: %v", err)
	}
}
