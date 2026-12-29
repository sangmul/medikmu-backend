package service_test

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/accounting/domain"
	"github.com/sangmul/medikmu-backend/internal/accounting/service"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

type fakeStore struct {
	entries  []domain.Entry
	closes   map[string]domain.DayClose
	claims   []domain.Claim
	claimed  map[string]bool
	n        int
	facility string
	months   map[string]*domain.MonthClose
	posted   map[string]bool
	rules    *domain.PayRules
	payouts  []domain.Payout
	doctors  []domain.Doctor
	fakeTax
}

func newFake(fac string) *fakeStore {
	return &fakeStore{closes: map[string]domain.DayClose{}, claimed: map[string]bool{}, facility: fac}
}

func (f *fakeStore) Timezone(context.Context, string) (string, error) { return "Asia/Jakarta", nil }
func (f *fakeStore) ManualBetween(_ context.Context, _ string, from, to time.Time) ([]domain.Entry, error) {
	var out []domain.Entry
	for _, e := range f.entries {
		if !e.At.Before(from) && e.At.Before(to) {
			out = append(out, e)
		}
	}
	return out, nil
}
func (f *fakeStore) CreateEntry(_ context.Context, _, _ string, e domain.Entry) (domain.Entry, error) {
	for _, x := range f.entries {
		if e.Reverses != "" && x.Reverses == e.Reverses {
			return domain.Entry{}, domain.ErrAlreadyReversed
		}
	}
	f.n++
	e.ID, e.Source = fmt.Sprintf("manual:%d", f.n), domain.SourceManual
	f.entries = append(f.entries, e)
	return e, nil
}
func (f *fakeStore) ManualEntry(_ context.Context, _, id string) (domain.Entry, error) {
	for _, e := range f.entries {
		if e.ID == "manual:"+id {
			return e, nil
		}
	}
	return domain.Entry{}, domain.ErrEntryNotFound
}
func (f *fakeStore) IsReversed(_ context.Context, _, id string) (bool, error) {
	for _, e := range f.entries {
		if e.Reverses == id {
			return true, nil
		}
	}
	return false, nil
}
func (f *fakeStore) CreateDayClose(_ context.Context, _, by string, c domain.DayClose) (domain.DayClose, error) {
	if _, ok := f.closes[c.Date]; ok {
		return domain.DayClose{}, domain.ErrDayAlreadyClosed
	}
	f.n++
	c.ID, c.ClosedByID, c.ClosedAt = fmt.Sprintf("c%d", f.n), by, time.Now()
	f.closes[c.Date] = c
	return c, nil
}
func (f *fakeStore) DayClose(_ context.Context, _, date string) (*domain.DayClose, error) {
	if c, ok := f.closes[date]; ok {
		return &c, nil
	}
	return nil, nil
}
func (f *fakeStore) DayClosesBetween(_ context.Context, _, from, to, after string, limit int) ([]domain.DayClose, error) {
	var out []domain.DayClose
	for d, c := range f.closes {
		if d >= from && d <= to && (after == "" || d < after) {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Date > out[j].Date })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
func (f *fakeStore) CreateClaim(_ context.Context, _, _ string, c domain.Claim, now time.Time) (domain.Claim, error) {
	for _, it := range c.Items {
		if f.claimed[it.Kind+":"+it.ID] {
			return domain.Claim{}, domain.ErrItemAlreadyClaimed
		}
	}
	for _, it := range c.Items {
		f.claimed[it.Kind+":"+it.ID] = true
	}
	f.n++
	c.ID, c.Number, c.CreatedAt = fmt.Sprintf("k%d", f.n), fmt.Sprintf("CLM-26-%04d", len(f.claims)+1), now
	f.claims = append(f.claims, c)
	return c, nil
}
func (f *fakeStore) Claim(_ context.Context, _, id string) (domain.Claim, error) {
	for _, c := range f.claims {
		if c.ID == id {
			return c, nil
		}
	}
	return domain.Claim{}, domain.ErrClaimNotFound
}
func (f *fakeStore) ListClaims(context.Context, string, string, string, int) ([]domain.Claim, error) {
	return f.claims, nil
}
func (f *fakeStore) ClaimedItems(context.Context, string) (map[string]bool, error) {
	return f.claimed, nil
}
func (f *fakeStore) Submit(_ context.Context, _, id string, at time.Time) (domain.Claim, error) {
	for i, c := range f.claims {
		if c.ID == id {
			if c.Status != domain.ClaimDraft {
				return domain.Claim{}, domain.ErrInvalidTransition
			}
			f.claims[i].Status, f.claims[i].SubmittedAt = domain.ClaimSubmitted, &at
			return f.claims[i], nil
		}
	}
	return domain.Claim{}, domain.ErrClaimNotFound
}
func (f *fakeStore) MarkPaid(_ context.Context, _, id, ref string, at time.Time, check func(domain.Claim) error) (domain.Claim, error) {
	for i, c := range f.claims {
		if c.ID == id {
			if err := check(c); err != nil {
				return domain.Claim{}, err
			}
			f.claims[i].Status, f.claims[i].PaidAt, f.claims[i].Reference = domain.ClaimPaid, &at, ref
			return f.claims[i], nil
		}
	}
	return domain.Claim{}, domain.ErrClaimNotFound
}
func (f *fakeStore) ClaimsPaidBetween(_ context.Context, _ string, from, to time.Time) ([]domain.Claim, error) {
	var out []domain.Claim
	for _, c := range f.claims {
		if c.PaidAt != nil && !c.PaidAt.Before(from) && c.PaidAt.Before(to) {
			out = append(out, c)
		}
	}
	return out, nil
}

func monthOf(t time.Time) string { return t.In(time.FixedZone("WIB", 7*3600)).Format("2006-01") }

func (f *fakeStore) Locked(_ context.Context, _ string, at time.Time) (bool, error) {
	m, ok := f.months[monthOf(at)]
	return ok && m.LockedAt != nil, nil
}
func (f *fakeStore) month(m string) *domain.MonthClose {
	if f.months == nil {
		f.months = map[string]*domain.MonthClose{}
	}
	if f.months[m] == nil {
		f.months[m] = &domain.MonthClose{Month: m, Confirmed: map[string]bool{}}
	}
	return f.months[m]
}
func (f *fakeStore) MonthClose(_ context.Context, _, m string) (domain.MonthClose, error) {
	return *f.month(m), nil
}
func (f *fakeStore) SetConfirmation(_ context.Context, _, m, check string, on bool) (domain.MonthClose, error) {
	c := f.month(m)
	if c.LockedAt != nil {
		return domain.MonthClose{}, domain.ErrMonthLocked
	}
	c.Confirmed[check], c.PreparedAt, c.PreparedByID = on, nil, ""
	return *c, nil
}
func (f *fakeStore) Prepare(_ context.Context, _, m, by string, at time.Time) (domain.MonthClose, error) {
	c := f.month(m)
	if c.LockedAt != nil {
		return domain.MonthClose{}, domain.ErrMonthLocked
	}
	c.PreparedByID, c.PreparedAt = by, &at
	return *c, nil
}
func (f *fakeStore) Lock(_ context.Context, _, m, by string, at time.Time, check func(domain.MonthClose) error) (domain.MonthClose, error) {
	c := f.month(m)
	if c.LockedAt != nil {
		return domain.MonthClose{}, domain.ErrMonthLocked
	}
	if err := check(*c); err != nil {
		return domain.MonthClose{}, err
	}
	c.LockedByID, c.LockedAt = by, &at
	return *c, nil
}
func (f *fakeStore) PostStock(_ context.Context, _, _ string, ids []string, e domain.Entry) (domain.Entry, error) {
	for _, id := range ids {
		if f.posted[id] {
			return domain.Entry{}, domain.ErrAlreadyPosted
		}
	}
	if f.posted == nil {
		f.posted = map[string]bool{}
	}
	for _, id := range ids {
		f.posted[id] = true
	}
	f.n++
	e.ID = fmt.Sprintf("manual:%d", f.n)
	f.entries = append(f.entries, e)
	return e, nil
}
func (f *fakeStore) PostedStock(context.Context, string, []string) (map[string]bool, error) {
	if f.posted == nil {
		return map[string]bool{}, nil
	}
	return f.posted, nil
}

type fakeBills struct {
	bills []domain.PaidBill
	dx    map[string][]domain.Dx
	open  int
}

func (f *fakeBills) PaidBetween(_ context.Context, _ string, from, to time.Time) ([]domain.PaidBill, error) {
	var out []domain.PaidBill
	for _, b := range f.bills {
		if !b.PaidAt.Before(from) && b.PaidAt.Before(to) {
			out = append(out, b)
		}
	}
	return out, nil
}
func (f *fakeBills) PaidByIDs(_ context.Context, _ string, ids []string) ([]domain.PaidBill, error) {
	var out []domain.PaidBill
	for _, b := range f.bills {
		for _, id := range ids {
			if b.ID == id {
				out = append(out, b)
			}
		}
	}
	return out, nil
}
func (f *fakeBills) OpenCount(context.Context, string) (int, error) { return f.open, nil }
func (f *fakeBills) Diagnoses(_ context.Context, _ string, b domain.PaidBill) ([]domain.Dx, error) {
	return f.dx[b.ID], nil
}

type rec struct{ actions []string }

func (r *rec) Record(_ context.Context, e audit.Entry) error {
	r.actions = append(r.actions, e.Action)
	return nil
}

type lockAll struct{}

func (lockAll) Locked(context.Context, string, time.Time) (bool, error) { return true, nil }

var (
	admin   = authctx.Principal{UserID: "u1", FacilityID: "f1", Role: "admin"}
	finance = authctx.Principal{UserID: "u2", FacilityID: "f1", Role: "finance"}
	staff   = authctx.Principal{UserID: "u3", FacilityID: "f1", Role: "staff"}
	now     = time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC) // 17:00 WIB
)

func setup(opts ...service.Option) (*service.Service, *fakeStore, *fakeBills, *rec) {
	st, b, r := newFake("f1"), &fakeBills{dx: map[string][]domain.Dx{}}, &rec{}
	s := service.New(st, b, r, append([]service.Option{service.WithClock(func() time.Time { return now })}, opts...)...)
	return s, st, b, r
}

func paid(id, num string, at time.Time, method string, lines ...domain.BillLine) domain.PaidBill {
	return domain.PaidBill{ID: id, Number: num, PatientName: "Pasien " + id, Date: at.Format("2006-01-02"), PaidAt: at, Method: method, Lines: lines}
}

func code(err error) string {
	var ve *domain.ValidationError
	if errors.As(err, &ve) {
		if ve.Code != "" {
			return ve.Code
		}
		return "invalid_request"
	}
	return fmt.Sprint(err)
}

func TestRoles(t *testing.T) {
	s, _, _, _ := setup()
	ctx := context.Background()
	for _, p := range []authctx.Principal{staff, {UserID: "x"}, {UserID: "x", FacilityID: "f1", Role: "doctor"}} {
		if _, err := s.Accounts(p); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%v reads accounts: %v", p.Role, err)
		}
		if _, err := s.Journal(ctx, p, service.JournalQuery{From: "2026-11-01", To: "2026-11-29"}); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%v reads journal: %v", p.Role, err)
		}
	}
	if _, err := s.Accounts(finance); err != nil {
		t.Errorf("finance reads: %v", err)
	}
	in := service.EntryInput{Memo: "Rent", Line: []domain.Line{{Account: "5300", Debit: 5}, {Account: "1120", Credit: 5}}}
	if _, err := s.CreateEntry(ctx, finance, in); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("finance writes: %v", err)
	}
	if _, err := s.Reverse(ctx, finance, "manual:1"); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("finance reverses: %v", err)
	}
	if _, err := s.CloseDay(ctx, finance, "2026-11-29", service.CloseInput{}); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("finance closes: %v", err)
	}
	if _, err := s.CreateClaim(ctx, finance, []service.ItemRef{{Kind: "bill", ID: "x"}}); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("finance claims: %v", err)
	}
	if _, err := s.SubmitClaim(ctx, finance, "k"); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("finance submits: %v", err)
	}
	if _, err := s.MarkClaimPaid(ctx, finance, "k", service.PaidInput{}); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("finance marks paid: %v", err)
	}
}

func TestManualEntryAndReversal(t *testing.T) {
	s, _, b, r := setup()
	ctx := context.Background()
	b.bills = []domain.PaidBill{paid("b1", "BIL-1", now.Add(-time.Hour), "cash", domain.BillLine{Kind: "consultation", Amount: 100000})}

	bad := []service.EntryInput{
		{Memo: "Rent", Line: []domain.Line{{Account: "5300", Debit: 100}, {Account: "1120", Credit: 90}}},
		{Memo: "Rent", Line: []domain.Line{{Account: "5300", Debit: 100}}},
		{Memo: "x", Line: []domain.Line{{Account: "5300", Debit: 100}, {Account: "1120", Credit: 100}}},
	}
	wantCodes := []string{"entry_unbalanced", "invalid_request", "invalid_request"}
	for i, in := range bad {
		if _, err := s.CreateEntry(ctx, admin, in); code(err) != wantCodes[i] {
			t.Errorf("case %d: %v", i, err)
		}
	}
	e, err := s.CreateEntry(ctx, admin, service.EntryInput{Memo: "November rent", Ref: "RENT-11", Line: []domain.Line{{Account: "5300", Debit: 6000000}, {Account: "1120", Credit: 6000000}}})
	if err != nil || e.Auto || e.Source != "manual" || !e.At.Equal(now) {
		t.Fatalf("create: %v %+v", err, e)
	}
	rev, err := s.Reverse(ctx, admin, e.ID)
	if err != nil || rev.Reverses != e.ID || rev.Memo != "Reversal of November rent" {
		t.Fatalf("reverse: %v %+v", err, rev)
	}
	if _, err := s.Reverse(ctx, admin, e.ID); !errors.Is(err, domain.ErrAlreadyReversed) {
		t.Errorf("reverse twice: %v", err)
	}
	// A derived entry can be reversed too, once.
	if _, err := s.Reverse(ctx, admin, "bill:b1"); err != nil {
		t.Errorf("reverse a bill entry: %v", err)
	}
	if _, err := s.Reverse(ctx, admin, "bill:b1"); !errors.Is(err, domain.ErrAlreadyReversed) {
		t.Errorf("reverse a bill entry twice: %v", err)
	}
	for _, id := range []string{"bill:nope", "manual:nope", "garbage", "close:nope", ""} {
		if _, err := s.Reverse(ctx, admin, id); !errors.Is(err, domain.ErrEntryNotFound) {
			t.Errorf("reverse %q: %v", id, err)
		}
	}
	// The books stay balanced after the reversals.
	sheet, _, err := s.BalanceSheet(ctx, admin, "2026-11-29")
	if err != nil || !sheet.Balanced {
		t.Errorf("sheet %v %+v", err, sheet)
	}
	want := []string{"accounting.entry.create", "accounting.entry.reverse", "accounting.entry.reverse"}
	if strings.Join(r.actions, ",") != strings.Join(want, ",") {
		t.Errorf("audit %v", r.actions)
	}
}

func TestMonthLocked(t *testing.T) {
	s, _, _, _ := setup(service.WithLocks(lockAll{}))
	ctx := context.Background()
	in := service.EntryInput{Memo: "November rent", Line: []domain.Line{{Account: "5300", Debit: 5}, {Account: "1120", Credit: 5}}}
	if _, err := s.CreateEntry(ctx, admin, in); !errors.Is(err, domain.ErrMonthLocked) {
		t.Errorf("entry: %v", err)
	}
	if _, err := s.CloseDay(ctx, admin, "2026-11-29", service.CloseInput{}); !errors.Is(err, domain.ErrMonthLocked) {
		t.Errorf("close: %v", err)
	}
}

func TestJournalFiltersAndPaging(t *testing.T) {
	s, st, b, _ := setup()
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		b.bills = append(b.bills, paid(fmt.Sprint("b", i), fmt.Sprintf("BIL-%d", i), now.Add(-time.Duration(i)*time.Hour), "cash", domain.BillLine{Kind: "lab", Amount: 1000 * int64(i+1)}))
	}
	st.entries = append(st.entries, domain.Entry{ID: "manual:m", At: now.Add(-30 * time.Minute), Source: "manual", Memo: "Office rent", Lines: []domain.Line{{Account: "5300", Debit: 7}, {Account: "1120", Credit: 7}}})

	page, err := s.Journal(ctx, finance, service.JournalQuery{From: "2026-11-29", To: "2026-11-29", Limit: 4})
	if err != nil || len(page.Entries) != 4 || page.NextCursor == "" {
		t.Fatalf("page 1: %v %d %q", err, len(page.Entries), page.NextCursor)
	}
	if page.Debit != page.Credit || page.Debit != 1000+2000+3000+4000+5000+7 {
		t.Errorf("totals cover every matching entry: %d %d", page.Debit, page.Credit)
	}
	if page.Entries[0].ID != "bill:b0" {
		t.Errorf("newest first: %s", page.Entries[0].ID)
	}
	p2, err := s.Journal(ctx, finance, service.JournalQuery{From: "2026-11-29", To: "2026-11-29", Limit: 4, Cursor: page.NextCursor})
	if err != nil || len(p2.Entries) != 2 || p2.NextCursor != "" {
		t.Fatalf("page 2: %v %d", err, len(p2.Entries))
	}
	seen := map[string]bool{}
	for _, e := range append(page.Entries, p2.Entries...) {
		if seen[e.ID] {
			t.Errorf("duplicate %s", e.ID)
		}
		seen[e.ID] = true
	}
	for name, q := range map[string]service.JournalQuery{
		"source":  {Source: "manual"},
		"account": {Account: "5300"},
		"memo":    {Q: "OFFICE"},
	} {
		q.From, q.To = "2026-11-29", "2026-11-29"
		p, err := s.Journal(ctx, finance, q)
		if err != nil || len(p.Entries) != 1 || p.Entries[0].ID != "manual:m" {
			t.Errorf("%s filter: %v %v", name, err, p.Entries)
		}
	}
	if p, _ := s.Journal(ctx, finance, service.JournalQuery{From: "2026-11-29", To: "2026-11-29", Q: "BIL-3"}); len(p.Entries) != 1 {
		t.Errorf("reference search: %d", len(p.Entries))
	}
	for name, q := range map[string]service.JournalQuery{
		"no dates":   {},
		"bad date":   {From: "29-11-2026", To: "2026-11-29"},
		"reversed":   {From: "2026-11-29", To: "2026-11-01"},
		"too long":   {From: "2025-01-01", To: "2026-11-29"},
		"bad source": {From: "2026-11-01", To: "2026-11-29", Source: "x"},
		"bad acct":   {From: "2026-11-01", To: "2026-11-29", Account: "1"},
		"bad limit":  {From: "2026-11-01", To: "2026-11-29", Limit: 500},
	} {
		if _, err := s.Journal(ctx, finance, q); code(err) != "invalid_request" {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := s.Journal(ctx, finance, service.JournalQuery{From: "2026-11-01", To: "2026-11-29", Cursor: "@@"}); !errors.Is(err, domain.ErrInvalidCursor) {
		t.Errorf("cursor: %v", err)
	}
}

func TestDayClose(t *testing.T) {
	s, st, b, r := setup()
	ctx := context.Background()
	day := time.Date(2026, 11, 29, 2, 0, 0, 0, time.UTC) // 09:00 WIB
	b.bills = []domain.PaidBill{
		paid("c1", "BIL-1", day, "cash", domain.BillLine{Kind: "consultation", Amount: 1000000}),
		paid("q1", "BIL-2", day, "qris", domain.BillLine{Kind: "medicine", Amount: 960000}),
		paid("d1", "BIL-3", day, "debit_card", domain.BillLine{Kind: "lab", Amount: 420000}),
		paid("p1", "BIL-4", day, "cash", domain.BillLine{Kind: "consultation", Amount: 620000, Covered: true}, domain.BillLine{Kind: "other", Amount: 840000}),
	}
	b.open = 2
	v, err := s.DayClose(ctx, finance, "2026-11-29")
	f := v.Figures
	if err != nil || f.Cash != 1840000 || f.QRIS != 960000 || f.Card != 420000 || f.Insurers != 620000 || f.Fees != 13020 || f.ExpectedCash != 1840000 || f.Prescriptions != 960000 || f.TotalSales != 3840000 || f.OpenBills != 2 || v.Close != nil {
		t.Fatalf("figures: %v %+v", err, f)
	}
	for name, in := range map[string]service.CloseInput{
		"difference without a reason": {CountedCash: 1790000},
		"short reason":                {CountedCash: 1790000, Reason: "ab"},
	} {
		if _, err := s.CloseDay(ctx, admin, "2026-11-29", in); code(err) != "reason_required" {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := s.CloseDay(ctx, admin, "2026-11-29", service.CloseInput{CountedCash: -1}); code(err) != "invalid_request" {
		t.Errorf("negative: %v", err)
	}
	if _, err := s.CloseDay(ctx, admin, "2026-12-30", service.CloseInput{CountedCash: 0}); code(err) != "invalid_request" {
		t.Errorf("future day: %v", err)
	}
	if _, err := s.CloseDay(ctx, admin, "nope", service.CloseInput{}); code(err) != "invalid_request" {
		t.Errorf("bad date: %v", err)
	}
	c, err := s.CloseDay(ctx, admin, "2026-11-29", service.CloseInput{CountedCash: 1790000, Reason: "Change given short on two receipts"})
	if err != nil || c.Difference != -50000 || !c.NeedsReview || c.Fees != 13020 || c.ExpectedCash != 1840000 {
		t.Fatalf("close: %v %+v", err, c)
	}
	if _, err := s.CloseDay(ctx, admin, "2026-11-29", service.CloseInput{CountedCash: 1840000}); !errors.Is(err, domain.ErrDayAlreadyClosed) {
		t.Errorf("second close: %v", err)
	}
	// The close posts fees and the cash difference into the journal at that day.
	p, err := s.Journal(ctx, admin, service.JournalQuery{From: "2026-11-29", To: "2026-11-29", Source: "day_close"})
	if err != nil || len(p.Entries) != 1 || p.Debit != 13020+50000 {
		t.Errorf("close entry: %v %+v", err, p)
	}
	// Small difference: no review. Exact count: no reason needed.
	st.closes = map[string]domain.DayClose{}
	if c, err := s.CloseDay(ctx, admin, "2026-11-29", service.CloseInput{CountedCash: 1839000, Reason: "Coins"}); err != nil || c.NeedsReview {
		t.Errorf("small difference: %v %+v", err, c)
	}
	st.closes = map[string]domain.DayClose{}
	if c, err := s.CloseDay(ctx, admin, "2026-11-29", service.CloseInput{CountedCash: 1840000}); err != nil || c.NeedsReview || c.Difference != 0 {
		t.Errorf("exact: %v %+v", err, c)
	}
	if pg, err := s.ListDayCloses(ctx, finance, "", "", "", 0); err != nil || len(pg.Data) != 1 {
		t.Errorf("list: %v %+v", err, pg)
	}
	if got := strings.Count(strings.Join(r.actions, ","), "accounting.day.close"); got != 3 {
		t.Errorf("audit rows %d", got)
	}
}

func TestClaims(t *testing.T) {
	s, _, b, r := setup()
	ctx := context.Background()
	d := time.Date(2026, 11, 29, 3, 0, 0, 0, time.UTC)
	icd := []domain.Dx{{Code: "R50.9", Title: "Fever", Primary: false}, {Code: "J06.9", Title: "URI", Primary: true}}
	b.bills = []domain.PaidBill{
		paid("ok1", "BIL-1", d, "cash", domain.BillLine{Kind: "consultation", Amount: 185000, Covered: true}),
		paid("nodx", "BIL-2", d, "cash", domain.BillLine{Kind: "consultation", Amount: 150000, Covered: true}),
		paid("priv", "BIL-3", d, "cash", domain.BillLine{Kind: "consultation", Amount: 100000}),
		paid("ok2", "BIL-4", d.AddDate(0, 0, 1), "cash", domain.BillLine{Kind: "consultation", Amount: 40000, Covered: true}, domain.BillLine{Kind: "other", Amount: 5000}),
	}
	b.dx["ok1"], b.dx["ok2"] = icd, []domain.Dx{{Code: "A09", Title: "Diarrhoea", Primary: true}}
	b.dx["nodx"] = []domain.Dx{{Code: "", Title: "free text", Primary: true}}

	items, err := s.Unclaimed(ctx, finance)
	if err != nil || len(items) != 3 {
		t.Fatalf("unclaimed: %v %d", err, len(items))
	}
	for _, it := range items {
		switch it.ID {
		case "nodx":
			if it.Problem != "The diagnosis has no ICD-10 code." {
				t.Errorf("problem %q", it.Problem)
			}
		case "ok1":
			if it.Problem != "" || it.Amount != 185000 || it.Dx[0].Code != "J06.9" || it.Label != "BIL-1 Pasien ok1" {
				t.Errorf("ok1 %+v", it)
			}
		}
	}
	if _, err := s.CreateClaim(ctx, admin, nil); code(err) != "invalid_request" {
		t.Errorf("no items: %v", err)
	}
	if _, err := s.CreateClaim(ctx, admin, []service.ItemRef{{Kind: "pharmacy_sale", ID: "x"}}); code(err) != "invalid_request" {
		t.Errorf("pharmacy: %v", err)
	}
	if _, err := s.CreateClaim(ctx, admin, []service.ItemRef{{Kind: "bill", ID: "ok1"}, {Kind: "bill", ID: "ok1"}}); code(err) != "invalid_request" {
		t.Errorf("twice: %v", err)
	}
	if _, err := s.CreateClaim(ctx, admin, []service.ItemRef{{Kind: "bill", ID: "ghost"}}); code(err) != "invalid_request" {
		t.Errorf("unknown bill: %v", err)
	}
	_, err = s.CreateClaim(ctx, admin, []service.ItemRef{{Kind: "bill", ID: "ok1"}, {Kind: "bill", ID: "nodx"}, {Kind: "bill", ID: "priv"}})
	var ve *domain.ValidationError
	if !errors.As(err, &ve) || ve.Code != "claim_blocked" || len(ve.Fields) != 2 || ve.Fields["priv"] == "" || ve.Fields["nodx"] == "" {
		t.Fatalf("blocked: %v", err)
	}
	c, err := s.CreateClaim(ctx, admin, []service.ItemRef{{Kind: "bill", ID: "ok1"}, {Kind: "bill", ID: "ok2"}})
	if err != nil || c.Total != 225000 || c.Status != "draft" || c.From != "2026-11-29" || c.To != "2026-11-30" || c.Items[0].Dx[0].Code != "J06.9" || !c.Items[0].Dx[0].Primary {
		t.Fatalf("create: %v %+v", err, c)
	}
	if _, err := s.CreateClaim(ctx, admin, []service.ItemRef{{Kind: "bill", ID: "ok1"}}); !errors.Is(err, domain.ErrItemAlreadyClaimed) {
		t.Errorf("claimed twice: %v", err)
	}
	if left, _ := s.Unclaimed(ctx, finance); len(left) != 1 || left[0].ID != "nodx" {
		t.Errorf("unclaimed after: %+v", left)
	}

	// draft -> submitted -> paid only.
	if _, err := s.MarkClaimPaid(ctx, admin, c.ID, service.PaidInput{}); !errors.Is(err, domain.ErrInvalidTransition) {
		t.Errorf("paid from draft: %v", err)
	}
	if got, err := s.SubmitClaim(ctx, admin, c.ID); err != nil || got.Status != "submitted" || got.SubmittedAt == nil {
		t.Errorf("submit: %v %+v", err, got)
	}
	if _, err := s.SubmitClaim(ctx, admin, c.ID); !errors.Is(err, domain.ErrInvalidTransition) {
		t.Errorf("submit twice: %v", err)
	}
	if _, err := s.MarkClaimPaid(ctx, admin, c.ID, service.PaidInput{PaidOn: "2026-12-30"}); code(err) != "invalid_request" {
		t.Errorf("future payment: %v", err)
	}
	got, err := s.MarkClaimPaid(ctx, admin, c.ID, service.PaidInput{PaidOn: "2026-11-28", Reference: "P-CARE-77812"})
	if err != nil || got.Status != "paid" || got.PaidAt == nil || got.Reference != "P-CARE-77812" {
		t.Fatalf("paid: %v %+v", err, got)
	}
	if _, err := s.MarkClaimPaid(ctx, admin, c.ID, service.PaidInput{}); !errors.Is(err, domain.ErrInvalidTransition) {
		t.Errorf("paid twice: %v", err)
	}
	if _, err := s.SubmitClaim(ctx, admin, "ghost"); !errors.Is(err, domain.ErrClaimNotFound) {
		t.Errorf("unknown: %v", err)
	}
	// Paid claim: Dr bank, Cr receivable in the journal, dated at the payment.
	p, err := s.Journal(ctx, admin, service.JournalQuery{From: "2026-11-28", To: "2026-11-28", Source: "bpjs_claims"})
	if err != nil || len(p.Entries) != 1 || p.Debit != 225000 {
		t.Errorf("claim entry: %v %+v", err, p)
	}
	want := "accounting.claim.create,accounting.claim.submit,accounting.claim.paid"
	if strings.Join(r.actions, ",") != want {
		t.Errorf("audit %v", r.actions)
	}
}

func TestOverview(t *testing.T) {
	s, _, b, _ := setup()
	ctx := context.Background()
	b.open = 3
	at := now.Add(-2 * time.Hour)
	b.bills = []domain.PaidBill{
		paid("a", "B1", at, "cash", domain.BillLine{Kind: "consultation", Amount: 100000}),
		paid("b", "B2", at, "qris", domain.BillLine{Kind: "lab", Amount: 50000}),
		paid("c", "B3", at.AddDate(0, 0, -3), "bpjs", domain.BillLine{Kind: "consultation", Amount: 80000, Covered: true}),
	}
	o, err := s.Overview(ctx, finance, 7)
	if err != nil || len(o.SalesPerDay) != 7 || o.To != "2026-11-29" || o.From != "2026-11-23" {
		t.Fatalf("overview: %v %+v", err, o)
	}
	if o.Cash != 100000 || o.QRIS != 50000 || o.Insurers != 80000 || o.ReceivableBPJS != 80000 || o.CashOnHand != 100000 || o.OpenBills != 3 {
		t.Errorf("cards %+v", o)
	}
	if last := o.SalesPerDay[6]; last.Date != "2026-11-29" || last.Total != 150000 {
		t.Errorf("today %+v", last)
	}
	if _, err := s.Overview(ctx, finance, 14); code(err) != "invalid_request" {
		t.Errorf("days: %v", err)
	}
	if o, err := s.Overview(ctx, finance, 0); err != nil || len(o.SalesPerDay) != 30 {
		t.Errorf("default days: %v", err)
	}
}
