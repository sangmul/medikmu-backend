package service

import (
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/accounting/domain"
)

var t0 = time.Date(2026, 11, 29, 3, 5, 41, 0, time.UTC)

func sums(e domain.Entry) (int64, int64) { return e.Sums() }

func TestBillEntry(t *testing.T) {
	tests := []struct {
		name   string
		bill   domain.PaidBill
		want   map[string][2]int64 // account -> debit, credit
		wantOK bool
	}{
		{
			name: "cash bill, consultation and lab",
			bill: domain.PaidBill{ID: "b1", Number: "BIL-26-00012", PaidAt: t0, Method: "cash", Lines: []domain.BillLine{{Kind: "consultation", Amount: 150000}, {Kind: "lab", Amount: 75000}}},
			want: map[string][2]int64{"1100": {225000, 0}, "4100": {0, 150000}, "4200": {0, 75000}}, wantOK: true,
		},
		{
			name: "qris goes to clearing",
			bill: domain.PaidBill{ID: "b2", Number: "BIL-26-2", PaidAt: t0, Method: "qris", Lines: []domain.BillLine{{Kind: "medicine", Amount: 40000}, {Kind: "document", Amount: 10000}}},
			want: map[string][2]int64{"1110": {50000, 0}, "4300": {0, 40000}, "4400": {0, 10000}}, wantOK: true,
		},
		{
			name: "bpjs covered part is a receivable",
			bill: domain.PaidBill{ID: "b3", Number: "BIL-26-3", PaidAt: t0, Method: "cash", Lines: []domain.BillLine{{Kind: "consultation", Amount: 150000, Covered: true}, {Kind: "other", Amount: 35000}}},
			want: map[string][2]int64{"1100": {35000, 0}, "1200": {150000, 0}, "4100": {0, 150000}, "4400": {0, 35000}}, wantOK: true,
		},
		{
			name: "everything covered: no money line",
			bill: domain.PaidBill{ID: "b4", Number: "BIL-26-4", PaidAt: t0, Method: "bpjs", Lines: []domain.BillLine{{Kind: "consultation", Amount: 90000, Covered: true}}},
			want: map[string][2]int64{"1200": {90000, 0}, "4100": {0, 90000}}, wantOK: true,
		},
		{name: "empty bill posts nothing", bill: domain.PaidBill{ID: "b5", PaidAt: t0, Method: "cash"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e, ok := BillEntry(tc.bill)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v", ok)
			}
			if !ok {
				return
			}
			d, c := sums(e)
			if d != c {
				t.Errorf("unbalanced: %d vs %d", d, c)
			}
			got := map[string][2]int64{}
			for _, l := range e.Lines {
				got[l.Account] = [2]int64{l.Debit, l.Credit}
			}
			if len(got) != len(tc.want) {
				t.Errorf("lines = %v, want %v", got, tc.want)
			}
			for k, v := range tc.want {
				if got[k] != v {
					t.Errorf("account %s = %v, want %v", k, got[k], v)
				}
			}
			if e.ID != "bill:"+tc.bill.ID || !e.Auto || e.Source != domain.SourceVisitBills || !e.At.Equal(t0) {
				t.Errorf("entry header: %+v", e)
			}
		})
	}
}

func TestFees(t *testing.T) {
	tests := []struct{ qris, card, want int64 }{
		{0, 0, 0},
		{960000, 420000, 13020}, // 6720 + 6300
		{1000, 0, 7},
		{100, 0, 1}, // 0.7 rounds up
		{50, 0, 0},  // 0.35 rounds down
		{0, 100, 2}, // 1.5 rounds half up
	}
	for _, tc := range tests {
		if got := Fees(tc.qris, tc.card); got != tc.want {
			t.Errorf("Fees(%d,%d) = %d, want %d", tc.qris, tc.card, got, tc.want)
		}
	}
}

func TestDayCloseEntry(t *testing.T) {
	tests := []struct {
		name string
		c    domain.DayClose
		want map[string][2]int64
	}{
		{"fees and a short count", domain.DayClose{ID: "c", Date: "2026-11-29", Fees: 16720, Difference: -50000},
			map[string][2]int64{"5200": {16720, 0}, "1110": {0, 16720}, "5900": {50000, 0}, "1100": {0, 50000}}},
		{"cash over", domain.DayClose{ID: "c", Date: "2026-11-29", Difference: 1000}, map[string][2]int64{"1100": {1000, 0}, "5900": {0, 1000}}},
		{"nothing to post", domain.DayClose{ID: "c", Date: "2026-11-29"}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e, ok := DayCloseEntry(tc.c, t0)
			if ok != (tc.want != nil) {
				t.Fatalf("ok = %v", ok)
			}
			if !ok {
				return
			}
			if d, c := sums(e); d != c {
				t.Errorf("unbalanced %d %d", d, c)
			}
			for _, l := range e.Lines {
				if tc.want[l.Account] != [2]int64{l.Debit, l.Credit} {
					t.Errorf("%s = %d/%d", l.Account, l.Debit, l.Credit)
				}
			}
			if e.ID != "close:c" || e.Source != domain.SourceDayClose {
				t.Errorf("header %+v", e)
			}
		})
	}
}

func TestClaimPaidEntry(t *testing.T) {
	paid := t0
	e, ok := ClaimPaidEntry(domain.Claim{ID: "k", Number: "CLM-26-0001", Total: 185000, PaidAt: &paid})
	if !ok || e.Lines[0] != (domain.Line{Account: "1120", Debit: 185000}) || e.Lines[1] != (domain.Line{Account: "1200", Credit: 185000}) || e.Source != domain.SourceBPJSClaims {
		t.Errorf("claim entry: %v %+v", ok, e)
	}
	if _, ok := ClaimPaidEntry(domain.Claim{ID: "k", Total: 1}); ok {
		t.Error("an unpaid claim posts nothing")
	}
}

func TestReversal(t *testing.T) {
	orig := domain.Entry{ID: "bill:b1", Memo: "Payment, bill X", Ref: "X", Lines: []domain.Line{{Account: "1100", Debit: 100}, {Account: "4100", Credit: 100}}}
	r := Reversal(orig, t0)
	if r.Reverses != "bill:b1" || r.Memo != "Reversal of Payment, bill X" || r.Source != domain.SourceManual || r.Auto {
		t.Errorf("header %+v", r)
	}
	if r.Lines[0] != (domain.Line{Account: "1100", Credit: 100}) || r.Lines[1] != (domain.Line{Account: "4100", Debit: 100}) {
		t.Errorf("lines %+v", r.Lines)
	}
}

func TestCheckManual(t *testing.T) {
	ok := []domain.Line{{Account: "5300", Debit: 6000000}, {Account: "1120", Credit: 6000000}}
	tests := []struct {
		name     string
		e        domain.Entry
		wantCode string // "" valid
		field    string
	}{
		{"valid", domain.Entry{Memo: "November rent", Lines: ok}, "", ""},
		{"short memo", domain.Entry{Memo: "ab", Lines: ok}, "invalid_request", "memo"},
		{"one line", domain.Entry{Memo: "November rent", Lines: ok[:1]}, "invalid_request", "lines"},
		{"unknown account", domain.Entry{Memo: "November rent", Lines: []domain.Line{{Account: "9999", Debit: 1}, {Account: "1120", Credit: 1}}}, "invalid_request", "lines"},
		{"both sides", domain.Entry{Memo: "November rent", Lines: []domain.Line{{Account: "5300", Debit: 1, Credit: 1}, {Account: "1120", Credit: 0, Debit: 0}}}, "invalid_request", "lines"},
		{"negative", domain.Entry{Memo: "November rent", Lines: []domain.Line{{Account: "5300", Debit: -1}, {Account: "1120", Credit: -1}}}, "invalid_request", "lines"},
		{"empty line", domain.Entry{Memo: "November rent", Lines: []domain.Line{{Account: "5300"}, {Account: "1120", Credit: 5}}}, "invalid_request", "lines"},
		{"unbalanced", domain.Entry{Memo: "November rent", Lines: []domain.Line{{Account: "5300", Debit: 100}, {Account: "1120", Credit: 90}}}, "entry_unbalanced", "debit"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ve := CheckManual(tc.e)
			if tc.wantCode == "" {
				if ve != nil {
					t.Fatalf("unexpected %v", ve.Fields)
				}
				return
			}
			if ve == nil {
				t.Fatal("expected an error")
			}
			code := ve.Code
			if code == "" {
				code = "invalid_request"
			}
			if code != tc.wantCode || ve.Fields[tc.field] == "" {
				t.Errorf("code %q fields %v", code, ve.Fields)
			}
			if tc.wantCode == "entry_unbalanced" && (ve.Fields["debit"] != "100" || ve.Fields["credit"] != "90") {
				t.Errorf("details %v", ve.Fields)
			}
		})
	}
}

// A generated month of activity: every entry balances, so the sheet balances and profit matches the P&L.
func TestReportsOnGeneratedData(t *testing.T) {
	var es []domain.Entry
	for i := 0; i < 40; i++ {
		method := []string{"cash", "qris", "debit_card", "bpjs"}[i%4]
		lines := []domain.BillLine{{Kind: "consultation", Amount: 100000 + int64(i)*1000, Covered: method == "bpjs"}, {Kind: "medicine", Amount: 20000}, {Kind: "lab", Amount: 35000}}
		if e, ok := BillEntry(domain.PaidBill{ID: itoa(int64(i)), Number: "N" + itoa(int64(i)), PaidAt: t0, Method: method, Lines: lines}); ok {
			es = append(es, e)
		}
	}
	es = append(es,
		domain.Entry{Lines: []domain.Line{{Account: "1120", Debit: 15000000}, {Account: "3000", Credit: 15000000}}},
		domain.Entry{Lines: []domain.Line{{Account: "5300", Debit: 6000000}, {Account: "1120", Credit: 6000000}}},
		domain.Entry{Lines: []domain.Line{{Account: "5100", Debit: 500000}, {Account: "1300", Credit: 500000}}},
	)
	for _, e := range es {
		if d, c := e.Sums(); d != c {
			t.Fatalf("unbalanced entry %+v", e)
		}
	}
	sheet := BalanceSheet(es)
	if !sheet.Balanced {
		t.Errorf("sheet does not balance: %+v", sheet)
	}
	pl := ProfitAndLoss(es)
	var profit int64
	for _, l := range sheet.Equity {
		if l.Code == "P&L" {
			profit = l.Amount
		}
	}
	if profit != pl.NetProfit {
		t.Errorf("profit to date %d != net profit %d", profit, pl.NetProfit)
	}
	if pl.Cost != 500000 || pl.TotalRevenue-pl.Cost != pl.GrossProfit || pl.NetProfit != pl.GrossProfit-pl.TotalExpenses || pl.TotalExpenses != 6000000 {
		t.Errorf("pnl %+v", pl)
	}
	if pl.Margin == nil {
		t.Error("margin should be set")
	}
	if empty := ProfitAndLoss(nil); empty.Margin != nil || empty.NetProfit != 0 {
		t.Errorf("empty pnl %+v", empty)
	}
	if es := BalanceSheet(nil); !es.Balanced || len(es.Assets) != 0 {
		t.Errorf("empty sheet %+v", es)
	}
}

func TestReportRoundsMargin(t *testing.T) {
	es := []domain.Entry{
		{Lines: []domain.Line{{Account: "1100", Debit: 30450000}, {Account: "4100", Credit: 30450000}}},
		{Lines: []domain.Line{{Account: "5100", Debit: 5120000}, {Account: "1300", Credit: 5120000}}},
	}
	pl := ProfitAndLoss(es)
	if pl.Margin == nil || *pl.Margin != 0.832 || pl.GrossProfit != 25330000 {
		t.Errorf("margin %v gross %d", pl.Margin, pl.GrossProfit)
	}
}
