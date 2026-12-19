package service_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/accounting/domain"
	"github.com/sangmul/medikmu-backend/internal/accounting/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

func (f *fakeStore) PayRules(context.Context, string) (domain.PayRules, bool, error) {
	if f.rules == nil {
		return domain.PayRules{}, false, nil
	}
	return *f.rules, true, nil
}
func (f *fakeStore) SavePayRules(_ context.Context, _, _ string, r domain.PayRules) (domain.PayRules, error) {
	at := time.Now()
	r.UpdatedAt = &at
	f.rules = &r
	return r, nil
}
func (f *fakeStore) Doctors(context.Context, string) ([]domain.Doctor, error) { return f.doctors, nil }
func (f *fakeStore) DoctorName(_ context.Context, _, id string) (string, error) {
	for _, d := range f.doctors {
		if d.ID == id {
			return d.Name, nil
		}
	}
	return "", domain.ErrUserNotFound
}
func (f *fakeStore) CreatePayout(_ context.Context, _, by string, p domain.Payout) (domain.Payout, error) {
	for _, x := range f.payouts {
		if x.DoctorID == p.DoctorID && x.Month == p.Month {
			return domain.Payout{}, domain.ErrAlreadySetAside
		}
	}
	f.n++
	p.ID, p.AccruedByID, p.AccruedBy = fmt.Sprintf("p%d", f.n), by, "Admin"
	f.payouts = append(f.payouts, p)
	return p, nil
}
func (f *fakeStore) Payout(_ context.Context, _, id string) (domain.Payout, error) {
	for _, p := range f.payouts {
		if p.ID == id {
			return p, nil
		}
	}
	return domain.Payout{}, domain.ErrPayoutNotFound
}
func (f *fakeStore) PayoutFor(_ context.Context, _, doc, month string) (*domain.Payout, error) {
	for _, p := range f.payouts {
		if p.DoctorID == doc && p.Month == month {
			return &p, nil
		}
	}
	return nil, nil
}
func (f *fakeStore) ListPayouts(_ context.Context, _ string, fl domain.PayoutFilter) ([]domain.Payout, error) {
	var out []domain.Payout
	for _, p := range f.payouts {
		if (fl.DoctorID == "" || p.DoctorID == fl.DoctorID) && (fl.Month == "" || p.Month == fl.Month) {
			out = append(out, p)
		}
	}
	return out, nil
}
func (f *fakeStore) Pay(_ context.Context, _, id, by string, at time.Time, check func(domain.Payout) error) (domain.Payout, error) {
	for i, p := range f.payouts {
		if p.ID == id {
			if p.PaidAt != nil {
				return domain.Payout{}, domain.ErrAlreadyPaid
			}
			if err := check(p); err != nil {
				return domain.Payout{}, err
			}
			f.payouts[i].PaidAt, f.payouts[i].PaidByID, f.payouts[i].PaidBy = &at, by, "Admin"
			return f.payouts[i], nil
		}
	}
	return domain.Payout{}, domain.ErrPayoutNotFound
}
func (f *fakeStore) PayoutsTouching(_ context.Context, _ string, from, to time.Time) ([]domain.Payout, error) {
	var out []domain.Payout
	for _, p := range f.payouts {
		in := func(t time.Time) bool { return !t.Before(from) && t.Before(to) }
		if in(p.AccruedAt) || (p.PaidAt != nil && in(*p.PaidAt)) {
			out = append(out, p)
		}
	}
	return out, nil
}

var wib = time.FixedZone("WIB", 7*3600)

func line(kind, label string, amount int64, covered bool) domain.BillLine {
	return domain.BillLine{Kind: kind, Label: label, Amount: amount, Covered: covered}
}

func TestEarningsFor(t *testing.T) {
	rules := domain.DefaultPayRules() // 70 % / 100 % / 2.5 %
	start := time.Date(2026, 10, 1, 0, 0, 0, 0, wib)
	end := time.Date(2026, 11, 1, 0, 0, 0, 0, wib)
	mk := func(id, doctor string, at time.Time, lines ...domain.BillLine) domain.PaidBill {
		b := paid(id, "BIL-"+id, at, "cash", lines...)
		b.DoctorID = doctor
		return b
	}
	bills := []domain.PaidBill{
		mk("1", "d1", time.Date(2026, 10, 28, 10, 0, 0, 0, wib), line("consultation", "In-person consultation", 150000, false), line("other", "Injection", 45000, false)),
		mk("2", "d1", time.Date(2026, 10, 3, 10, 0, 0, 0, wib), line("consultation", "Consultation", 100001, false)),                          // 70000.7 -> 70001
		mk("3", "d1", time.Date(2026, 10, 4, 10, 0, 0, 0, wib), line("consultation", "Consultation", 90000, true)),                            // BPJS: skipped
		mk("4", "d2", time.Date(2026, 10, 5, 10, 0, 0, 0, wib), line("consultation", "Consultation", 500000, false)),                          // another doctor
		mk("5", "d1", time.Date(2026, 10, 31, 23, 59, 59, 0, wib), line("consultation", "Consultation", 10000, false)),                        // last second of October, WIB
		mk("6", "d1", time.Date(2026, 11, 1, 0, 0, 0, 0, wib), line("consultation", "Consultation", 777000, false)),                           // November
		mk("7", "d1", time.Date(2026, 9, 30, 23, 59, 59, 0, wib), line("consultation", "Consultation", 777000, false)),                        // September
		mk("8", "d1", time.Date(2026, 10, 6, 10, 0, 0, 0, wib), line("other", "Admin fee", 20000, false), line("lab", "Blood", 60000, false)), // not a share
		mk("9", "d1", time.Date(2026, 10, 7, 10, 0, 0, 0, wib), line("other", "VACCINATION BCG", 80000, false)),                               // procedure, case-insensitive
	}
	e := service.EarningsFor(bills, "d1", wib, start, end, rules)
	if e.ConsultCount != 3 || e.ConsultPaid != 260001 || e.ConsultShare != 105000+70001+7000 {
		t.Errorf("consultations: %+v", e)
	}
	if e.ProcedureCount != 2 || e.ProcedurePaid != 125000 || e.ProcedureShare != 125000 {
		t.Errorf("procedures: %+v", e)
	}
	wantEarned := int64(105000 + 70001 + 7000 + 125000)
	if e.Earned != wantEarned || e.Tax != (wantEarned*250+5000)/10000 || e.Net != e.Earned-e.Tax {
		t.Errorf("totals: %+v", e)
	}
	if len(e.Visits) != 4 {
		t.Fatalf("visits %d: %+v", len(e.Visits), e.Visits)
	}
	for _, v := range e.Visits {
		if v.Number == "BIL-1" && (v.Consult != 105000 || v.Procedure != 45000 || v.Share != 150000 || v.What != "In-person consultation + Injection" || v.Date != "2026-10-28") {
			t.Errorf("visit 1: %+v", v)
		}
	}
	if other := service.EarningsFor(bills, "nobody", wib, start, end, rules); other.Earned != 0 || len(other.Visits) != 0 {
		t.Errorf("a doctor with no bills: %+v", other)
	}
	// Different rates.
	half := domain.PayRules{ConsultBP: 5000, ProcedureBP: 0, TaxBP: 0}
	if h := service.EarningsFor(bills, "d1", wib, start, end, half); h.Earned != 130001 || h.Tax != 0 || h.ProcedureShare != 0 {
		t.Errorf("half: %+v", h)
	}
}

func TestPayoutEntries(t *testing.T) {
	at := time.Date(2026, 11, 1, 2, 0, 0, 0, time.UTC)
	p := domain.Payout{ID: "p1", DoctorName: "dr. A", Month: "2026-10", Earned: 6165000, Tax: 154125, Net: 6010875, AccruedAt: at}
	es := service.PayoutEntries(p)
	if len(es) != 1 || es[0].Lines[0] != (domain.Line{Account: "5400", Debit: 6165000}) || es[0].Lines[1] != (domain.Line{Account: "2200", Credit: 6165000}) {
		t.Fatalf("accrued: %+v", es)
	}
	paidAt := at.AddDate(0, 0, 4)
	p.PaidAt = &paidAt
	es = service.PayoutEntries(p)
	if len(es) != 2 || es[1].ID != "payout:p1:paid" || es[1].Source != "doctor_pay" {
		t.Fatalf("paid: %+v", es)
	}
	for _, e := range es {
		if d, c := e.Sums(); d != c {
			t.Errorf("unbalanced %+v", e)
		}
	}
	got := map[string][2]int64{}
	for _, l := range es[1].Lines {
		got[l.Account] = [2]int64{l.Debit, l.Credit}
	}
	if got["2200"] != [2]int64{6165000, 0} || got["2300"] != [2]int64{0, 154125} || got["1120"] != [2]int64{0, 6010875} {
		t.Errorf("payment lines %v", got)
	}
	// No tax: no tax line.
	p.Tax, p.Net = 0, p.Earned
	if es := service.PayoutEntries(p); len(es[1].Lines) != 2 {
		t.Errorf("no tax: %+v", es[1].Lines)
	}
}

func payFixture(t *testing.T) (*service.Service, *fakeStore, *fakeBills, *rec) {
	t.Helper()
	s, st, b, r := setup(service.WithClock(func() time.Time { return time.Date(2026, 11, 2, 3, 0, 0, 0, time.UTC) })) // 10:00 WIB on 2 Nov
	st.doctors = []domain.Doctor{{ID: "d1", Name: "dr. Anindya"}, {ID: "d2", Name: "dr. Budi"}}
	at := time.Date(2026, 10, 20, 3, 0, 0, 0, time.UTC)
	b1 := paid("b1", "BIL-1", at, "cash", line("consultation", "Consultation", 150000, false), line("other", "Injection", 45000, false))
	b1.DoctorID = "d1"
	b2 := paid("b2", "BIL-2", at, "cash", line("consultation", "Consultation", 100000, false))
	b2.DoctorID = "d2"
	b.bills = []domain.PaidBill{b1, b2}
	return s, st, b, r
}

func TestPayRulesValidation(t *testing.T) {
	s, st, _, r := payFixture(t)
	ctx := context.Background()
	got, err := s.PayRules(ctx, finance)
	if err != nil || got.ConsultBP != 7000 || got.PayoutDay != 5 || got.UpdatedAt != nil {
		t.Fatalf("defaults: %v %+v", err, got)
	}
	if _, err := s.PayRules(ctx, staff); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("staff reads: %v", err)
	}
	if _, err := s.UpdatePayRules(ctx, finance, service.PayRulesInput{ConsultShare: 70, ProcedureShare: 100, TaxRate: 2.5, PayoutDay: 5}); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("finance writes: %v", err)
	}
	uuid := "9a1b2c3d-4e5f-4a6b-8c7d-0e1f2a3b4c5d"
	st.doctors = append(st.doctors, domain.Doctor{ID: uuid, Name: "dr. C"})
	ok := service.PayRulesInput{ConsultShare: 70, ProcedureShare: 100, TaxRate: 2.5, PayoutDay: 5}
	cases := map[string]func(in *service.PayRulesInput){
		"consult over 100":      func(in *service.PayRulesInput) { in.ConsultShare = 100.5 },
		"consult negative":      func(in *service.PayRulesInput) { in.ConsultShare = -1 },
		"three decimals":        func(in *service.PayRulesInput) { in.ProcedureShare = 33.333 },
		"tax over 50":           func(in *service.PayRulesInput) { in.TaxRate = 50.01 },
		"day 0":                 func(in *service.PayRulesInput) { in.PayoutDay = 0 },
		"day 29":                func(in *service.PayRulesInput) { in.PayoutDay = 29 },
		"account number":        func(in *service.PayRulesInput) { in.Bank = map[string]string{uuid: "BCA 1234567890"} },
		"spaced account number": func(in *service.PayRulesInput) { in.Bank = map[string]string{uuid: "BCA 1234 5678 90"} },
		"dashed account number": func(in *service.PayRulesInput) { in.Bank = map[string]string{uuid: "BCA 123-456-789"} },
		"bad key":               func(in *service.PayRulesInput) { in.Bank = map[string]string{"not-a-uuid": "BCA ending 4821"} },
		"not a doctor": func(in *service.PayRulesInput) {
			in.Bank = map[string]string{"11111111-1111-4111-8111-111111111111": "BCA ending 4821"}
		},
		"too long": func(in *service.PayRulesInput) { in.Bank = map[string]string{uuid: strings.Repeat("a", 61)} },
	}
	for name, mut := range cases {
		in := ok
		mut(&in)
		if _, err := s.UpdatePayRules(ctx, admin, in); code(err) != "invalid_request" {
			t.Errorf("%s: %v", name, err)
		}
	}
	in := ok
	in.Bank = map[string]string{uuid: "BCA ending 4821"}
	saved, err := s.UpdatePayRules(ctx, admin, in)
	if err != nil || saved.TaxBP != 250 || saved.Bank[uuid] != "BCA ending 4821" || saved.UpdatedAt == nil {
		t.Fatalf("save: %v %+v", err, saved)
	}
	if r.actions[len(r.actions)-1] != "accounting.payrules.update" {
		t.Errorf("audit %v", r.actions)
	}
}

func TestDoctorsSeeOnlyTheirOwn(t *testing.T) {
	s, _, _, _ := payFixture(t)
	ctx := context.Background()
	d1 := authctx.Principal{UserID: "d1", FacilityID: "f1", Role: "doctor"}
	if res, err := s.Earnings(ctx, d1, "2026-10", "me"); err != nil || res.One == nil || res.One.DoctorID != "d1" || res.One.Earned.Earned != 105000+45000 {
		t.Fatalf("own earnings: %v %+v", err, res.One)
	}
	if _, err := s.Earnings(ctx, d1, "2026-10", "d1"); err != nil {
		t.Errorf("own id: %v", err)
	}
	if _, err := s.Earnings(ctx, d1, "2026-10", "d2"); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("a colleague's earnings: %v", err)
	}
	if _, err := s.Earnings(ctx, d1, "2026-10", ""); code(err) != "invalid_request" {
		t.Errorf("a doctor without doctor_id: %v", err)
	}
	if _, _, err := s.Statement(ctx, d1, "2026-10", "d2"); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("a colleague's statement: %v", err)
	}
	if _, err := s.ListPayouts(ctx, d1, service.PayoutsQuery{DoctorID: "d2"}); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("a colleague's payouts: %v", err)
	}
	if _, err := s.Earnings(ctx, staff, "2026-10", "d1"); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("staff: %v", err)
	}
	if _, err := s.Earnings(ctx, finance, "2026-10", "ghost"); !errors.Is(err, domain.ErrUserNotFound) {
		t.Errorf("unknown doctor: %v", err)
	}
	if _, err := s.Earnings(ctx, finance, "2026-13", "d1"); code(err) != "invalid_request" {
		t.Errorf("bad month: %v", err)
	}
	sum, err := s.Earnings(ctx, finance, "2026-10", "")
	if err != nil || len(sum.Summary) != 2 || sum.Summary[0].Earned != 150000 || sum.Summary[1].Earned != 70000 || sum.Summary[0].Status != "none" {
		t.Errorf("summary: %v %+v", err, sum.Summary)
	}
	// A doctor's own payouts list is filtered to them.
	if _, err := s.Accrue(ctx, admin, "d1", "2026-10"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Accrue(ctx, admin, "d2", "2026-10"); err != nil {
		t.Fatal(err)
	}
	pg, err := s.ListPayouts(ctx, d1, service.PayoutsQuery{})
	if err != nil || len(pg.Data) != 1 || pg.Data[0].DoctorID != "d1" {
		t.Errorf("own payouts: %v %+v", err, pg.Data)
	}
	if pg, _ := s.ListPayouts(ctx, finance, service.PayoutsQuery{}); len(pg.Data) != 2 {
		t.Errorf("finance sees all: %d", len(pg.Data))
	}
}

func TestAccrueAndPay(t *testing.T) {
	s, st, _, r := payFixture(t)
	ctx := context.Background()
	if _, err := s.Accrue(ctx, finance, "d1", "2026-10"); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("finance accrues: %v", err)
	}
	if _, err := s.Accrue(ctx, admin, "ghost", "2026-10"); !errors.Is(err, domain.ErrUserNotFound) {
		t.Errorf("not a doctor: %v", err)
	}
	var mne *domain.MonthNotEndedError
	if _, err := s.Accrue(ctx, admin, "d1", "2026-11"); !errors.As(err, &mne) || mne.Ends != "2026-11-30" || mne.From != "2026-12-01" {
		t.Errorf("accrue a running month: %v", err)
	}
	if _, err := s.Accrue(ctx, admin, "d1", "2026-09"); !errors.Is(err, domain.ErrNothingEarned) {
		t.Errorf("nothing earned: %v", err)
	}
	p, err := s.Accrue(ctx, admin, "d1", "2026-10")
	if err != nil || p.Earned != 150000 || p.Tax != 3750 || p.Net != 146250 || p.DoctorName != "dr. Anindya" || p.PaidAt != nil {
		t.Fatalf("accrue: %v %+v", err, p)
	}
	if _, err := s.Accrue(ctx, admin, "d1", "2026-10"); !errors.Is(err, domain.ErrAlreadySetAside) {
		t.Errorf("accrue twice: %v", err)
	}
	// Frozen: a later rule change does not move the set-aside month.
	st.rules = &domain.PayRules{ConsultBP: 1000, ProcedureBP: 1000, TaxBP: 5000, PayoutDay: 10, Bank: map[string]string{}}
	res, _ := s.Earnings(ctx, admin, "2026-10", "d1")
	if res.One.Earned.Earned != 150000 || res.One.Net != 146250 || res.One.Payout == nil || res.One.PayoutDate != "2026-11-10" {
		t.Errorf("frozen earnings: %+v", res.One)
	}
	// The accrual is in the journal, balanced.
	pg, _ := s.Journal(ctx, finance, service.JournalQuery{From: "2026-11-02", To: "2026-11-02", Source: "doctor_pay"})
	if len(pg.Entries) != 1 || pg.Debit != 150000 || pg.Credit != 150000 {
		t.Errorf("journal: %+v", pg)
	}

	if _, err := s.PayPayout(ctx, finance, p.ID, ""); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("finance pays: %v", err)
	}
	if _, err := s.PayPayout(ctx, admin, "ghost", ""); !errors.Is(err, domain.ErrPayoutNotFound) {
		t.Errorf("unknown payout: %v", err)
	}
	for name, on := range map[string]string{"future": "2026-11-05", "before accrual": "2026-11-01", "garbage": "x"} {
		if _, err := s.PayPayout(ctx, admin, p.ID, on); code(err) != "invalid_request" {
			t.Errorf("paid_on %s: %v", name, err)
		}
	}
	paid, err := s.PayPayout(ctx, admin, p.ID, "2026-11-02")
	if err != nil || paid.PaidAt == nil {
		t.Fatalf("pay: %v %+v", err, paid)
	}
	if _, err := s.PayPayout(ctx, admin, p.ID, ""); !errors.Is(err, domain.ErrAlreadyPaid) {
		t.Errorf("pay twice: %v", err)
	}
	pg, _ = s.Journal(ctx, finance, service.JournalQuery{From: "2026-11-02", To: "2026-11-02", Source: "doctor_pay"})
	if len(pg.Entries) != 2 || pg.Debit != pg.Credit || pg.Debit != 300000 {
		t.Errorf("journal after payment: %+v", pg)
	}
	sheet, _, _ := s.BalanceSheet(ctx, finance, "2026-11-02")
	liab := map[string]int64{}
	for _, l := range sheet.Liabilities {
		liab[l.Code] = l.Amount
	}
	if !sheet.Balanced || liab["2300"] != 3750 || liab["2200"] != 0 {
		t.Errorf("sheet: %+v", sheet)
	}
	want := "accounting.payout.accrue,accounting.payout.pay"
	if got := strings.Join(r.actions, ","); got != want {
		t.Errorf("audit %q", got)
	}
}

type lockSwitch struct{ on bool }

func (l *lockSwitch) Locked(context.Context, string, time.Time) (bool, error) { return l.on, nil }

func TestPayoutsRespectTheLock(t *testing.T) {
	sw := &lockSwitch{}
	s, st, b, _ := setup(service.WithLocks(sw), service.WithClock(func() time.Time { return time.Date(2026, 11, 2, 3, 0, 0, 0, time.UTC) }))
	st.doctors = []domain.Doctor{{ID: "d1", Name: "dr. A"}}
	bill := paid("b1", "BIL-1", time.Date(2026, 10, 20, 3, 0, 0, 0, time.UTC), "cash", line("consultation", "Consultation", 100000, false))
	bill.DoctorID = "d1"
	b.bills = []domain.PaidBill{bill}
	ctx := context.Background()
	sw.on = true
	if _, err := s.Accrue(ctx, admin, "d1", "2026-10"); !errors.Is(err, domain.ErrMonthLocked) {
		t.Errorf("accrue into a locked month: %v", err)
	}
	sw.on = false
	p, err := s.Accrue(ctx, admin, "d1", "2026-10")
	if err != nil {
		t.Fatal(err)
	}
	sw.on = true
	if _, err := s.PayPayout(ctx, admin, p.ID, ""); !errors.Is(err, domain.ErrMonthLocked) {
		t.Errorf("pay into a locked month: %v", err)
	}
}

func TestStatementCSV(t *testing.T) {
	s, _, b, r := payFixture(t)
	ctx := context.Background()
	b.bills[0].PatientName = "=HYPERLINK(\"http://x\")"
	body, name, err := s.Statement(ctx, finance, "2026-10", "d1")
	if err != nil || name != "statement-2026-10.csv" {
		t.Fatalf("statement: %v %s", err, name)
	}
	text := string(body)
	if !strings.HasPrefix(text, "\ufeffDoctor,dr. Anindya\n") || !strings.Contains(text, "Month,October 2026") || !strings.Contains(text, "Consultation share,70%") || !strings.Contains(text, "Tax rate (estimate),2.50%") {
		t.Errorf("header:\n%s", text)
	}
	for _, want := range []string{"Date,Bill,Patient,What,Consultation share,Procedure share,Your share", "Earned,,,,,,150000", "Tax held back (estimate),,,,,,-3750", "To be paid,,,,,,146250", `"'=HYPERLINK(""http://x"")"`} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
	if r.actions[len(r.actions)-1] != "accounting.statement.export" {
		t.Errorf("audit %v", r.actions)
	}
	if _, _, err := s.Statement(ctx, finance, "2026-10", ""); code(err) != "invalid_request" {
		t.Errorf("no doctor: %v", err)
	}
}
