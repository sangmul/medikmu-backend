package service_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/accounting/domain"
	"github.com/sangmul/medikmu-backend/internal/accounting/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// fakeTax is the in-memory tax part of the fake store.
type fakeTax struct {
	rules    map[string]domain.TaxRule
	ids      map[string][]byte
	slips    map[string]domain.TaxSlip
	taxPays  []domain.TaxPayment
	filings  map[string]domain.TaxFiling
	ticks    map[string]bool
	taxCount int
}

func (f *fakeTax) TaxRules(context.Context, string) ([]domain.TaxRule, error) {
	var out []domain.TaxRule
	for _, r := range f.rules {
		out = append(out, r)
	}
	return out, nil
}
func (f *fakeTax) SaveTaxRule(_ context.Context, _, _ string, r domain.TaxRule) error {
	if f.rules == nil {
		f.rules = map[string]domain.TaxRule{}
	}
	f.rules[r.ID] = r
	return nil
}
func (f *fakeTax) TaxIDs(_ context.Context, ids []string) (map[string][]byte, error) {
	out := map[string][]byte{}
	for _, id := range ids {
		if b, ok := f.ids[id]; ok {
			out[id] = b
		}
	}
	return out, nil
}
func (f *fakeTax) SetTaxID(_ context.Context, id string, b []byte) error {
	if f.ids == nil {
		f.ids = map[string][]byte{}
	}
	f.ids[id] = b
	return nil
}
func (f *fakeTax) DeleteTaxID(_ context.Context, id string) error { delete(f.ids, id); return nil }
func (f *fakeStore) PayoutsOfMonths(_ context.Context, _, from, to string) ([]domain.Payout, error) {
	var out []domain.Payout
	for _, p := range f.payouts {
		if p.Month >= from && p.Month <= to {
			out = append(out, p)
		}
	}
	return out, nil
}
func (f *fakeTax) CreateSlip(_ context.Context, _, by, doc string, year int, at time.Time) (domain.TaxSlip, error) {
	k := doc + "|" + string(rune('0'+year%10))
	if f.slips == nil {
		f.slips = map[string]domain.TaxSlip{}
	}
	if _, ok := f.slips[k]; ok {
		return domain.TaxSlip{}, domain.ErrSlipAlreadySent
	}
	sl := domain.TaxSlip{DoctorID: doc, Year: year, SentAt: at, SentBy: "Admin"}
	f.slips[k] = sl
	return sl, nil
}
func (f *fakeTax) SlipsOfYear(_ context.Context, _ string, year int) (map[string]domain.TaxSlip, error) {
	out := map[string]domain.TaxSlip{}
	for _, s := range f.slips {
		if s.Year == year {
			out[s.DoctorID] = s
		}
	}
	return out, nil
}
func (f *fakeTax) CreateTaxPayment(_ context.Context, _, _ string, p domain.TaxPayment) (domain.TaxPayment, error) {
	for _, x := range f.taxPays {
		if x.Month == p.Month {
			return domain.TaxPayment{}, domain.ErrTaxPaid
		}
	}
	f.taxCount++
	p.ID, p.PaidBy = "tp"+string(rune('0'+f.taxCount)), "Admin"
	f.taxPays = append(f.taxPays, p)
	return p, nil
}
func (f *fakeTax) TaxPaymentOf(_ context.Context, _, month string) (*domain.TaxPayment, error) {
	for _, x := range f.taxPays {
		if x.Month == month {
			return &x, nil
		}
	}
	return nil, nil
}
func (f *fakeTax) TaxPaymentsBetween(_ context.Context, _ string, from, to time.Time) ([]domain.TaxPayment, error) {
	var out []domain.TaxPayment
	for _, x := range f.taxPays {
		if !x.PaidAt.Before(from) && x.PaidAt.Before(to) {
			out = append(out, x)
		}
	}
	return out, nil
}
func (f *fakeTax) Filings(_ context.Context, _ string, keys []string) (map[string]domain.TaxFiling, error) {
	out := map[string]domain.TaxFiling{}
	for _, k := range keys {
		if v, ok := f.filings[k]; ok {
			out[k] = v
		}
	}
	return out, nil
}
func (f *fakeTax) CreateFiling(_ context.Context, _, _ string, fl domain.TaxFiling) (domain.TaxFiling, error) {
	if f.filings == nil {
		f.filings = map[string]domain.TaxFiling{}
	}
	if _, ok := f.filings[fl.Key]; ok {
		return domain.TaxFiling{}, domain.ErrAlreadyFiled
	}
	fl.FiledBy = "Admin"
	f.filings[fl.Key] = fl
	return fl, nil
}
func (f *fakeTax) DeleteFiling(_ context.Context, _, key string) (bool, error) {
	_, ok := f.filings[key]
	delete(f.filings, key)
	return ok, nil
}
func (f *fakeTax) Ticks(_ context.Context, _ string, keys []string) (map[string]bool, error) {
	out := map[string]bool{}
	for _, k := range keys {
		out[k] = f.ticks[k]
	}
	return out, nil
}
func (f *fakeTax) SetTick(_ context.Context, _, _, key string, on bool) error {
	if f.ticks == nil {
		f.ticks = map[string]bool{}
	}
	f.ticks[key] = on
	return nil
}

func TestDueDates(t *testing.T) {
	for _, c := range []struct {
		name, got, want string
	}{
		{"next month", service.MonthlyDue("2026-10", 10), "2026-11-10"},
		{"year rollover", service.MonthlyDue("2026-12", 10), "2027-01-10"},
		{"31st into a 30-day month", service.MonthlyDue("2026-03", 31), "2026-04-30"},
		{"31st into February", service.MonthlyDue("2026-01", 31), "2026-02-28"},
		{"31st into a leap February", service.MonthlyDue("2024-01", 31), "2024-02-29"},
		{"30th into a short February", service.MonthlyDue("2026-01", 30), "2026-02-28"},
		{"bad month", service.MonthlyDue("2026-13", 5), ""},
		{"yearly next year", service.YearlyDue(2026, 4, 30), "2027-04-30"},
		{"yearly January 31", service.YearlyDue(2026, 1, 31), "2027-01-31"},
		{"yearly into a leap February", service.YearlyDue(2023, 2, 30), "2024-02-29"},
		{"yearly into a short February", service.YearlyDue(2026, 2, 30), "2027-02-28"},
		{"yearly in a 30-day month", service.YearlyDue(2026, 6, 31), "2027-06-30"},
	} {
		if c.got != c.want {
			t.Errorf("%s: %q, want %q", c.name, c.got, c.want)
		}
	}
}

func TestTaxIDFormat(t *testing.T) {
	for in, want := range map[string]struct {
		out string
		ok  bool
	}{
		"3174.0101.0180.0001":   {"3174010101800001", true},
		"31.740.101.80-0000 1":  {"317401018000001", true},
		"  3174010101800001  ":  {"3174010101800001", true},
		"":                      {"", true},
		"317401010180000":       {"317401010180000", true},
		"31740101018000":        {"31740101018000", false},
		"31740101018000012":     {"31740101018000012", false},
		"3174010101800001a":     {"3174010101800001a", false},
		"NPWP 3174010101800001": {"NPWPP3174010101800001", false},
	} {
		out, ok := service.NormalizeTaxID(in)
		if ok != want.ok || (ok && out != want.out) {
			t.Errorf("%q: %q %v, want %q %v", in, out, ok, want.out, want.ok)
		}
	}
	if got := service.MaskTaxID("3174010101800001"); got != "************0001" {
		t.Errorf("mask %q", got)
	}
}

var taxKey = bytes.Repeat([]byte{7}, 32)

func taxFixture(t *testing.T, opts ...service.Option) (*service.Service, *fakeStore, *fakeBills, *rec) {
	t.Helper()
	s, st, b, r := setup(append([]service.Option{service.WithTaxIDKey(taxKey), service.WithClock(func() time.Time { return time.Date(2026, 11, 2, 3, 0, 0, 0, time.UTC) })}, opts...)...)
	st.doctors = []domain.Doctor{{ID: "d1", Name: "dr. Anindya"}, {ID: "d2", Name: "dr. Budi"}, {ID: "d3", Name: "dr. Citra"}}
	mk := func(id, doc string, at time.Time, amount int64) domain.PaidBill {
		b := paid(id, "BIL-"+id, at, "cash", line("consultation", "Consultation", amount, false))
		b.DoctorID = doc
		return b
	}
	b.bills = []domain.PaidBill{
		mk("s1", "d1", time.Date(2026, 9, 10, 3, 0, 0, 0, time.UTC), 1000000), // September, before any rule change
		mk("s2", "d2", time.Date(2026, 9, 11, 3, 0, 0, 0, time.UTC), 500000),
		mk("o1", "d1", time.Date(2026, 10, 20, 3, 0, 0, 0, time.UTC), 150000),
		mk("o2", "d2", time.Date(2026, 10, 21, 3, 0, 0, 0, time.UTC), 100000),
		mk("j1", "d3", time.Date(2026, 1, 5, 3, 0, 0, 0, time.UTC), 200000), // d3 only earned in January
	}
	return s, st, b, r
}

func TestTaxRules(t *testing.T) {
	s, _, _, r := taxFixture(t)
	ctx := context.Background()
	rules, err := s.TaxRules(ctx, finance)
	if err != nil || len(rules) != 5 {
		t.Fatalf("rules: %v %d", err, len(rules))
	}
	for _, v := range rules {
		if v.Verified || v.Source != nil {
			t.Errorf("%s must start not verified: %+v", v.ID, v)
		}
	}
	if rules[2].ID != "slips" || *rules[2].Month != 1 || rules[2].DueDay != 31 || rules[4].ID != "ppn" || *rules[4].Registered {
		t.Errorf("defaults: %+v", rules)
	}
	if _, err := s.TaxRules(ctx, staff); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("staff reads: %v", err)
	}
	src, day, reg := "PER-16/PJ/2016 art. 9", 20, true
	if _, err := s.UpdateTaxRules(ctx, finance, map[string]service.TaxRuleChange{"ppn": {Registered: &reg}}); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("finance writes: %v", err)
	}
	bad := map[string]map[string]service.TaxRuleChange{
		"unknown_rule":    {"pph99": {DueDay: &day}},
		"invalid_request": {"pph21_pay": {DueDay: func() *int { v := 32; return &v }()}},
	}
	for want, ch := range bad {
		if _, err := s.UpdateTaxRules(ctx, admin, ch); code(err) != want {
			t.Errorf("%s: %v", want, err)
		}
	}
	zero, m13 := 0, 13
	for name, ch := range map[string]service.TaxRuleChange{
		"day 0":             {DueDay: &zero},
		"month on monthly":  {Month: &day},
		"registered on pay": {Registered: &reg},
		"long source":       {Source: func() *string { v := strings.Repeat("x", 201); return &v }()},
	} {
		if _, err := s.UpdateTaxRules(ctx, admin, map[string]service.TaxRuleChange{"pph21_pay": ch}); code(err) != "invalid_request" {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := s.UpdateTaxRules(ctx, admin, map[string]service.TaxRuleChange{"annual": {Month: &m13}}); code(err) != "invalid_request" {
		t.Errorf("month 13: %v", err)
	}
	if _, err := s.UpdateTaxRules(ctx, admin, nil); code(err) != "invalid_request" {
		t.Errorf("no rules: %v", err)
	}
	got, err := s.UpdateTaxRules(ctx, admin, map[string]service.TaxRuleChange{"pph21_return": {DueDay: &day, Source: &src}, "ppn": {Registered: &reg}})
	if err != nil {
		t.Fatal(err)
	}
	if !got[1].Verified || *got[1].Source != src || got[1].DueDay != 20 || got[0].Verified || !*got[4].Registered || got[4].Verified {
		t.Errorf("after update: %+v", got)
	}
	// Only what changed: clearing the source un-verifies, the due day stays.
	empty := ""
	got, _ = s.UpdateTaxRules(ctx, admin, map[string]service.TaxRuleChange{"pph21_return": {Source: &empty}})
	if got[1].Verified || got[1].DueDay != 20 {
		t.Errorf("clear source: %+v", got[1])
	}
	if r.actions[len(r.actions)-1] != "accounting.tax.rules.update" {
		t.Errorf("audit %v", r.actions)
	}
}

func TestDoctorTaxIDs(t *testing.T) {
	s, st, _, r := taxFixture(t)
	ctx := context.Background()
	d1 := authctx.Principal{UserID: "d1", FacilityID: "f1", Role: "doctor"}
	d2 := authctx.Principal{UserID: "d2", FacilityID: "f1", Role: "doctor"}
	got, err := s.SetDoctorTaxID(ctx, admin, "d1", "3174.0101.0180.0001")
	if err != nil || got != "3174010101800001" {
		t.Fatalf("admin sets: %v %q", err, got)
	}
	if bytes.Contains(st.ids["d1"], []byte("3174")) || len(st.ids["d1"]) < 16+16 {
		t.Error("the stored value must be sealed")
	}
	if _, err := s.SetDoctorTaxID(ctx, finance, "d1", "3174010101800001"); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("finance sets: %v", err)
	}
	if _, err := s.SetDoctorTaxID(ctx, d1, "d2", "3174010101800002"); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("a doctor sets a colleague's: %v", err)
	}
	if _, err := s.SetDoctorTaxID(ctx, admin, "ghost", "3174010101800002"); !errors.Is(err, domain.ErrUserNotFound) {
		t.Errorf("not a doctor of the facility: %v", err)
	}
	if _, err := s.SetDoctorTaxID(ctx, admin, "d2", "12345"); code(err) != "invalid_tax_id" {
		t.Errorf("short: %v", err)
	}
	var ve *domain.ValidationError
	if _, err := s.SetDoctorTaxID(ctx, admin, "d2", "12345"); !errors.As(err, &ve) || ve.Fields["tax_id"] != "harus terdiri dari 15 atau 16 digit" {
		t.Errorf("the details reason must be Indonesian like the message: %v", err)
	}
	if _, err := s.SetOwnTaxID(ctx, staff, "3174010101800002"); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("staff sets own: %v", err)
	}
	if v, err := s.SetOwnTaxID(ctx, d2, "3174 0101 0180 0002"); err != nil || v != "3174010101800002" {
		t.Errorf("own: %v %q", err, v)
	}
	// A ciphertext copied to another user does not open: the user id is bound to it.
	st.ids["d3"] = st.ids["d1"]
	if _, err := s.Withholding(ctx, admin, "2026-01"); err == nil {
		t.Error("a sealed value moved to another user must not decrypt")
	}
	delete(st.ids, "d3")
	if v, err := s.SetOwnTaxID(ctx, d2, ""); err != nil || v != "" || st.ids["d2"] != nil {
		t.Errorf("remove: %v %q", err, v)
	}
	if r.actions[len(r.actions)-1] != "accounting.tax.taxid.update" {
		t.Errorf("audit %v", r.actions)
	}
	// No key: no storage.
	s2, _, _, _ := setup()
	if _, err := s2.SetOwnTaxID(ctx, d1, "3174010101800001"); !errors.Is(err, domain.ErrNoEncryptionKey) {
		t.Errorf("without key: %v", err)
	}
}

func TestWithholding(t *testing.T) {
	s, st, _, r := taxFixture(t)
	ctx := context.Background()
	if _, err := s.SetDoctorTaxID(ctx, admin, "d1", "3174010101800001"); err != nil {
		t.Fatal(err)
	}
	// September for d1 was set aside at the rates of the day: the payout is the record, later rule changes do not move it.
	st.payouts = append(st.payouts, domain.Payout{ID: "p-sep", DoctorID: "d1", DoctorName: "dr. Anindya", Month: "2026-09", Earned: 800000, Tax: 20000, Net: 780000, AccruedAt: time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC)})
	w, err := s.Withholding(ctx, finance, "2026-10")
	if err != nil {
		t.Fatal(err)
	}
	if len(w.Rows) != 3 {
		t.Fatalf("rows (d3 has no fee in October but one in the year): %+v", w.Rows)
	}
	d1, d2, d3 := w.Rows[0], w.Rows[1], w.Rows[2]
	if d3.DoctorID != "d3" || d3.Fee != 0 || d3.YearFee != 140000 || d3.YearHeld != 3500 {
		t.Errorf("d3: %+v", d3)
	}
	// October d1: 70 % of 150000 = 105000, tax 2.5 % = 2625. Year to date adds the frozen September 800000 / 20000.
	if d1.DoctorID != "d1" || d1.Fee != 105000 || d1.Held != 2625 || d1.YearFee != 905000 || d1.YearHeld != 22625 {
		t.Errorf("d1: %+v", d1)
	}
	// d2: October 70000 / 1750, September live 350000 / 8750.
	if d2.Fee != 70000 || d2.Held != 1750 || d2.YearFee != 420000 || d2.YearHeld != 10500 {
		t.Errorf("d2: %+v", d2)
	}
	if d1.TaxID != "************0001" || d2.TaxID != "" || d1.Slip != service.SlipReady || d2.Slip != service.SlipNoTaxID {
		t.Errorf("tax ids and slips: %+v %+v", d1, d2)
	}
	// d3 has no tax ID either but earned nothing this month: only doctors paid this month are flagged.
	if w.Fee != 175000 || w.Held != 4375 || w.SlipsSent != 0 || len(w.MissingTaxID) != 1 || w.MissingTaxID[0] != "dr. Budi" {
		t.Errorf("totals: %+v", w)
	}
	for _, a := range r.actions {
		if a == "accounting.tax.taxid.read" {
			t.Error("finance reading masked values must not log a full-value read")
		}
	}
	full, err := s.Withholding(ctx, admin, "2026-10")
	if err != nil || full.Rows[0].TaxID != "3174010101800001" {
		t.Fatalf("admin: %v %+v", err, full.Rows)
	}
	if r.actions[len(r.actions)-1] != "accounting.tax.taxid.read" {
		t.Errorf("the admin's read of full values is audited: %v", r.actions)
	}
	if _, err := s.Withholding(ctx, staff, "2026-10"); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("staff: %v", err)
	}
	if _, err := s.Withholding(ctx, admin, "October"); code(err) != "invalid_request" {
		t.Errorf("bad month: %v", err)
	}
	// January: only d3.
	jan, _ := s.Withholding(ctx, finance, "2026-01")
	if len(jan.Rows) != 1 || jan.Rows[0].DoctorID != "d3" || jan.Rows[0].Fee != 140000 || jan.Rows[0].Held != 3500 {
		t.Errorf("january: %+v", jan.Rows)
	}
	// The slip, once.
	if _, err := s.SendSlip(ctx, admin, "d2", 2026); !errors.Is(err, domain.ErrNoTaxID) {
		t.Errorf("no tax id: %v", err)
	}
	if _, err := s.SendSlip(ctx, finance, "d1", 2026); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("finance sends: %v", err)
	}
	if _, err := s.SendSlip(ctx, admin, "ghost", 2026); !errors.Is(err, domain.ErrUserNotFound) {
		t.Errorf("unknown doctor: %v", err)
	}
	if _, err := s.SendSlip(ctx, admin, "d1", 1999); code(err) != "invalid_request" {
		t.Errorf("year: %v", err)
	}
	if sl, err := s.SendSlip(ctx, admin, "d1", 2026); err != nil || sl.DoctorID != "d1" || sl.Year != 2026 {
		t.Fatalf("slip: %v %+v", err, sl)
	}
	if _, err := s.SendSlip(ctx, admin, "d1", 2026); !errors.Is(err, domain.ErrSlipAlreadySent) {
		t.Errorf("slip twice: %v", err)
	}
	w, _ = s.Withholding(ctx, finance, "2026-10")
	if w.SlipsSent != 1 || w.Rows[0].Slip != service.SlipSent {
		t.Errorf("after slip: %+v", w)
	}
	csv, name, err := s.WithholdingCSV(ctx, finance, "2026-10")
	want := "\ufeffDoctor,Tax ID,Fee,Held back,Slip\ndr. Anindya,************0001,105000,2625,sent\ndr. Budi,,70000,1750,no_tax_id\ndr. Citra,,0,0,no_tax_id\nTotal,,175000,4375,\n"
	if err != nil || name != "withholding-2026-10.csv" || string(csv) != want {
		t.Errorf("csv: %v %s\n%s", err, name, csv)
	}
}

func TestTaxPayment(t *testing.T) {
	s, _, _, r := taxFixture(t)
	ctx := context.Background()
	if _, err := s.PayTax(ctx, admin, "2026-10", "NTPN 1"); !errors.Is(err, domain.ErrNothingOwed) {
		t.Errorf("nothing owed: %v", err)
	}
	p1, err := s.Accrue(ctx, admin, "d1", "2026-10")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Accrue(ctx, admin, "d2", "2026-10"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PayTax(ctx, admin, "2026-10", ""); !errors.Is(err, domain.ErrNothingOwed) {
		t.Errorf("set aside is not paid: %v", err)
	}
	if _, err := s.PayPayout(ctx, admin, p1.ID, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PayTax(ctx, finance, "2026-10", ""); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("finance pays: %v", err)
	}
	if _, err := s.PayTax(ctx, admin, "2026-10", strings.Repeat("x", 101)); code(err) != "invalid_request" {
		t.Errorf("long reference: %v", err)
	}
	p, err := s.PayTax(ctx, admin, "2026-10", "  NTPN 7A91K2LM4Q82 ")
	if err != nil || p.Amount != 2625 || p.Reference != "NTPN 7A91K2LM4Q82" || p.Month != "2026-10" {
		t.Fatalf("pay: %v %+v", err, p)
	}
	if _, err := s.PayTax(ctx, admin, "2026-10", "again"); !errors.Is(err, domain.ErrTaxPaid) {
		t.Errorf("twice: %v", err)
	}
	if r.actions[len(r.actions)-1] != "accounting.tax.payment" {
		t.Errorf("audit %v", r.actions)
	}
	pg, _ := s.Journal(ctx, finance, service.JournalQuery{From: "2026-11-02", To: "2026-11-02", Source: "tax"})
	if len(pg.Entries) != 1 || pg.Debit != 2625 || pg.Credit != 2625 {
		t.Fatalf("journal: %+v", pg)
	}
	l := pg.Entries[0].Lines
	if l[0].Account != "2300" || l[0].Debit != 2625 || l[1].Account != "1120" || l[1].Credit != 2625 {
		t.Errorf("lines: %+v", l)
	}
	sheet, _, _ := s.BalanceSheet(ctx, finance, "2026-11-02")
	liab := map[string]int64{}
	for _, x := range sheet.Liabilities {
		liab[x.Code] = x.Amount
	}
	if !sheet.Balanced || liab["2300"] != 0 {
		t.Errorf("sheet: %+v", sheet)
	}
}

func TestTaxPaymentRespectsTheLock(t *testing.T) {
	sw := &lockSwitch{}
	s, _, _, _ := taxFixture(t, service.WithLocks(sw))
	ctx := context.Background()
	p, _ := s.Accrue(ctx, admin, "d1", "2026-10")
	if _, err := s.PayPayout(ctx, admin, p.ID, ""); err != nil {
		t.Fatal(err)
	}
	sw.on = true
	if _, err := s.PayTax(ctx, admin, "2026-10", ""); !errors.Is(err, domain.ErrMonthLocked) {
		t.Errorf("locked: %v", err)
	}
	sw.on = false
	if _, err := s.PayTax(ctx, admin, "2026-10", ""); err != nil {
		t.Errorf("open: %v", err)
	}
}

func TestObligations(t *testing.T) {
	s, st, _, _ := taxFixture(t)
	ctx := context.Background()
	if _, err := s.Obligations(ctx, staff, "2026-10"); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("staff: %v", err)
	}
	if _, err := s.Obligations(ctx, finance, "x"); code(err) != "invalid_request" {
		t.Errorf("month: %v", err)
	}
	byRule := func(o service.Obligations) map[string]service.Obligation {
		m := map[string]service.Obligation{}
		for _, x := range o.Obligations {
			m[x.RuleID] = x
		}
		return m
	}
	o, err := s.Obligations(ctx, finance, "2026-10")
	if err != nil || len(o.Obligations) != 5 {
		t.Fatalf("%v %+v", err, o)
	}
	m := byRule(o)
	if x := m["pph21_pay"]; x.Key != "pph21-pay:2026-10" || *x.Due != "2026-11-10" || x.Status != service.StatusBuilding || x.Amount != nil || x.Period != "October 2026" {
		t.Errorf("pay before payouts: %+v", x)
	}
	if x := m["pph21_return"]; x.Status != service.StatusNotStarted || *x.Due != "2026-11-20" || x.Verified {
		t.Errorf("return: %+v", x)
	}
	if x := m["slips"]; x.Key != "slips:2026" || *x.Due != "2027-01-31" || x.Status != service.StatusBuilding || x.AmountNote != "3 doctors" {
		t.Errorf("slips: %+v", x)
	}
	if x := m["annual"]; x.Key != "annual:2026" || *x.Due != "2027-04-30" || x.AmountNote != "profit so far" || x.Amount == nil || x.Status != service.StatusBuilding {
		t.Errorf("annual: %+v", x)
	}
	if x := m["ppn"]; x.Status != service.StatusNotRegistered || !x.Done || x.Due != nil || x.Period != "Monthly" {
		t.Errorf("ppn: %+v", x)
	}
	checks := map[string]service.FileCheck{}
	for _, c := range o.FileChecks {
		checks[c.ID] = c
	}
	if checks["bank"].OK || checks["taxid"].OK || !strings.HasPrefix(checks["taxid"].Title, "Doctors with no tax ID: 2") || checks["vouchers"].OK || checks["held"].OK {
		t.Errorf("checks: %+v", o.FileChecks)
	}

	// Doctors set aside and paid, tax IDs on file, slips sent, tax paid, returns filed, PPN registered.
	for _, d := range []string{"d1", "d2", "d3"} {
		if _, err := s.SetDoctorTaxID(ctx, admin, d, "3174010101800001"); err != nil {
			t.Fatal(err)
		}
		if d == "d3" {
			continue
		}
		if _, err := s.Accrue(ctx, admin, d, "2026-10"); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range append([]domain.Payout(nil), st.payouts...) {
		if _, err := s.PayPayout(ctx, admin, p.ID, ""); err != nil {
			t.Fatal(err)
		}
	}
	tp, _ := s.PayTax(ctx, admin, "2026-10", "NTPN 1")
	reg := true
	src := "advisor"
	_, _ = s.UpdateTaxRules(ctx, admin, map[string]service.TaxRuleChange{"ppn": {Registered: &reg}, "pph21_pay": {Source: &src}})
	for _, d := range []string{"d1", "d2", "d3"} {
		if _, err := s.SendSlip(ctx, admin, d, 2026); err != nil {
			t.Fatal(err)
		}
	}
	for _, k := range []string{"pph21-return:2026-10", "annual:2026", "ppn:2026-10"} {
		if _, err := s.MarkFiled(ctx, admin, k, "REF"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Tick(ctx, admin, "vouchers:2026-10", true); err != nil {
		t.Fatal(err)
	}
	_, _ = s.Confirm(ctx, admin, "2026-10", "bank", true)
	o, _ = s.Obligations(ctx, finance, "2026-10")
	m = byRule(o)
	if x := m["pph21_pay"]; x.Status != service.StatusPaid || !x.Done || *x.Amount != tp.Amount || !x.Verified {
		t.Errorf("pay: %+v", x)
	}
	for _, id := range []string{"pph21_return", "slips", "annual"} {
		if x := m[id]; x.Status != service.StatusFiled || !x.Done {
			t.Errorf("%s: %+v", id, x)
		}
	}
	if x := m["ppn"]; x.Status != service.StatusFiled || x.Due == nil || *x.Due != "2026-11-30" || x.Period != "October 2026" {
		t.Errorf("ppn registered: %+v", x)
	}
	for _, c := range o.FileChecks {
		if !c.OK {
			t.Errorf("all checks should pass: %+v", c)
		}
	}
	if !strings.Contains(o.FileChecks[3].Detail, "Rp 4.375") {
		t.Errorf("held detail: %q", o.FileChecks[3].Detail)
	}
}

func TestFilingsAndTicks(t *testing.T) {
	s, _, _, r := taxFixture(t)
	ctx := context.Background()
	for _, k := range []string{"pph21-return:2026", "annual:2026-10", "slips:2026", "pph21-return:2026-13", "x", "ppn:2026-1", "vouchers:2026-10", ""} {
		if _, err := s.MarkFiled(ctx, admin, k, ""); code(err) != "invalid_key" {
			t.Errorf("key %q: %v", k, err)
		}
	}
	if _, err := s.MarkFiled(ctx, finance, "annual:2026", ""); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("finance: %v", err)
	}
	for _, k := range []string{"pph21-return:2026-10", "annual:2026", "ppn:2026-10", "ppn:2026"} {
		if _, err := s.MarkFiled(ctx, admin, k, "BPE-1"); err != nil {
			t.Errorf("key %q: %v", k, err)
		}
	}
	if _, err := s.MarkFiled(ctx, admin, "annual:2026", ""); !errors.Is(err, domain.ErrAlreadyFiled) {
		t.Errorf("twice: %v", err)
	}
	if err := s.Unfile(ctx, admin, "annual:2026"); err != nil {
		t.Errorf("unfile: %v", err)
	}
	n := len(r.actions)
	if err := s.Unfile(ctx, admin, "annual:2026"); err != nil || len(r.actions) != n {
		t.Errorf("unfiling something not filed is quiet: %v", err)
	}
	if err := s.Unfile(ctx, finance, "annual:2026"); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("finance unfiles: %v", err)
	}
	if err := s.Unfile(ctx, admin, "bad"); code(err) != "invalid_key" {
		t.Errorf("unfile key: %v", err)
	}
	if err := s.Tick(ctx, admin, "annual:2026", true); code(err) != "invalid_key" {
		t.Errorf("tick key: %v", err)
	}
	if err := s.Tick(ctx, finance, "vouchers:2026-10", true); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("finance ticks: %v", err)
	}
	if err := s.Tick(ctx, admin, "vouchers:2026-10", true); err != nil {
		t.Error(err)
	}
	if err := s.Tick(ctx, admin, "vouchers:2026-10", false); err != nil {
		t.Error(err)
	}
}
