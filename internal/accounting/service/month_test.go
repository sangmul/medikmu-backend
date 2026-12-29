package service_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/accounting/domain"
	"github.com/sangmul/medikmu-backend/internal/accounting/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

type fakeInv struct {
	value      domain.StockValue
	moves      []domain.Movement
	signed     bool
	signedText string
}

func (f fakeInv) Value(context.Context, string, time.Time) (domain.StockValue, error) {
	return f.value, nil
}
func (f fakeInv) CountDifferences(_ context.Context, _ string, from, to time.Time) ([]domain.Movement, error) {
	var out []domain.Movement
	for _, m := range f.moves {
		d, _ := time.Parse("2006-01-02", m.Date)
		if !d.Before(from.Add(-24*time.Hour)) && d.Before(to) {
			out = append(out, m)
		}
	}
	return out, nil
}
func (f fakeInv) ControlledSigned(context.Context, string, string) (bool, string, error) {
	return f.signed, f.signedText, nil
}

func cost(n int64) *int64 { return &n }

var (
	admin2 = authctx.Principal{UserID: "u9", FacilityID: "f1", Role: "admin"}
	dec    = time.Date(2026, 12, 19, 5, 0, 0, 0, time.UTC) // 12:00 WIB, December is the open month
)

// A closed-out October: one day of takings, closed, and a cost entry.
func octoberBooks(s *service.Service, st *fakeStore, b *fakeBills) {
	at := time.Date(2026, 10, 5, 3, 0, 0, 0, time.UTC)
	b.bills = []domain.PaidBill{paid("o1", "BIL-O1", at, "qris", domain.BillLine{Kind: "consultation", Amount: 100000})}
	st.closes["2026-10-05"] = domain.DayClose{ID: "c1", Date: "2026-10-05"}
	st.entries = append(st.entries, domain.Entry{ID: "manual:rent", At: at, Source: "manual", Memo: "Rent", Lines: []domain.Line{{Account: "5300", Debit: 10}, {Account: "1120", Credit: 10}}})
}

func state(v service.MonthView, id string) string {
	for _, c := range v.Checks {
		if c.ID == id {
			return c.State
		}
	}
	return "?"
}

func TestMonthChecksAndFlow(t *testing.T) {
	s, st, b, r := setup(service.WithClock(func() time.Time { return dec }))
	ctx := context.Background()
	octoberBooks(s, st, b)

	v, err := s.Month(ctx, finance, "2026-10")
	if err != nil || len(v.Checks) != 8 || !v.Ended || v.Ready || v.Locked || v.CanPrepare || v.Blocker != "Finish the checks above first." {
		t.Fatalf("month: %v %+v", err, v)
	}
	want := map[string]string{"days": "ready", "bank": "open", "payouts": "open", "suppliers": "open", "stock": "ready", "controlled": "ready", "costs": "ready", "ppn": "open"}
	for id, w := range want {
		if state(v, id) != w {
			t.Errorf("check %s = %s, want %s", id, state(v, id), w)
		}
	}
	if v.Checks[0].Detail != "1 days with takings, all closed." || v.Checks[2].Detail == "" {
		t.Errorf("details: %q %q", v.Checks[0].Detail, v.Checks[2].Detail)
	}

	// Preparing too early or too soon.
	if _, err := s.Prepare(ctx, admin, "2026-10"); code(err) != "checks_not_ready" {
		t.Errorf("prepare with open checks: %v", err)
	}
	var ve *domain.ValidationError
	if _, err := s.Prepare(ctx, admin, "2026-12"); !errors.As(err, &ve) || ve.Code != "month_not_ended" || ve.Fields["ends"] != "2026-12-31" || ve.Fields["from"] != "2027-01-01" {
		t.Errorf("prepare an open month: %v", err)
	}
	if _, err := s.Prepare(ctx, staff, "2026-10"); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("staff prepares: %v", err)
	}

	// Ticks: only manual checks, only admins.
	if _, err := s.Confirm(ctx, admin, "2026-10", "days", true); code(err) != "not_manual_check" {
		t.Errorf("tick a computed check: %v", err)
	}
	if _, err := s.Confirm(ctx, admin, "2026-10", "nonsense", true); code(err) != "not_manual_check" {
		t.Errorf("tick an unknown check: %v", err)
	}
	if _, err := s.Confirm(ctx, finance, "2026-10", "bank", true); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("finance ticks: %v", err)
	}
	for _, id := range []string{"bank", "payouts", "suppliers", "ppn"} {
		if v, err = s.Confirm(ctx, admin, "2026-10", id, true); err != nil {
			t.Fatalf("tick %s: %v", id, err)
		}
	}
	if !v.Ready || !v.CanPrepare || v.Blocker != "" {
		t.Fatalf("all ticked: %+v", v)
	}

	// Prepare by finance; the same person cannot lock; a different admin can.
	pv, err := s.Prepare(ctx, finance, "2026-10")
	if err != nil || pv.Close.PreparedAt == nil || pv.Close.PreparedByID != "u2" {
		t.Fatalf("prepare: %v %+v", err, pv)
	}
	// Any tick change clears the prepared state.
	if v, _ = s.Confirm(ctx, admin, "2026-10", "bank", false); v.Close.PreparedAt != nil || v.Ready {
		t.Errorf("unticking keeps the prepare: %+v", v.Close)
	}
	if _, err := s.Lock(ctx, admin, "2026-10"); !errors.Is(err, domain.ErrNotPrepared) {
		t.Errorf("lock without a prepare: %v", err)
	}
	if _, err := s.Confirm(ctx, admin, "2026-10", "bank", true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Prepare(ctx, admin, "2026-10"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Lock(ctx, admin, "2026-10"); !errors.Is(err, domain.ErrSamePerson) {
		t.Errorf("the preparer locks: %v", err)
	}
	if _, err := s.Lock(ctx, finance, "2026-10"); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("finance locks: %v", err)
	}
	lv, err := s.Lock(ctx, admin2, "2026-10")
	if err != nil || !lv.Locked || lv.Close.LockedByID != "u9" || lv.Blocker != "This month is locked." {
		t.Fatalf("lock: %v %+v", err, lv)
	}
	if _, err := s.Lock(ctx, admin2, "2026-10"); !errors.Is(err, domain.ErrMonthLocked) {
		t.Errorf("lock twice: %v", err)
	}
	if _, err := s.Confirm(ctx, admin, "2026-10", "bank", false); !errors.Is(err, domain.ErrMonthLocked) {
		t.Errorf("tick a locked month: %v", err)
	}
	if _, err := s.Prepare(ctx, finance, "2026-10"); !errors.Is(err, domain.ErrMonthLocked) {
		t.Errorf("prepare a locked month: %v", err)
	}
	if got := len(r.actions); got == 0 || r.actions[len(r.actions)-1] != "accounting.month.lock" {
		t.Errorf("audit %v", r.actions)
	}
	for _, bad := range []string{"2026-13", "26-10", "1999-12", "2026-1", ""} {
		if _, err := s.Month(ctx, finance, bad); code(err) != "invalid_request" {
			t.Errorf("month %q: %v", bad, err)
		}
	}
}

// Every writer refuses a date in a locked month.
func TestLockBlocksEveryWriter(t *testing.T) {
	s, st, b, _ := setup(service.WithClock(func() time.Time { return dec }), service.WithInventory(fakeInv{moves: []domain.Movement{{ID: "mv1", Date: "2026-10-20", Product: "A", Qty: -1, UnitCost: cost(10)}}}))
	ctx := context.Background()
	octoberBooks(s, st, b)
	b.bills = nil // no takings: nothing to close in October
	st.closes = map[string]domain.DayClose{}
	st.month("2026-10").LockedAt = func() *time.Time { t := dec; return &t }()
	in := service.EntryInput{At: ptr(time.Date(2026, 10, 20, 3, 0, 0, 0, time.UTC)), Memo: "Late invoice", Line: []domain.Line{{Account: "5300", Debit: 5}, {Account: "1120", Credit: 5}}}
	writers := map[string]func() error{
		"manual entry": func() error { _, err := s.CreateEntry(ctx, admin, in); return err },
		"day close":    func() error { _, err := s.CloseDay(ctx, admin, "2026-10-20", service.CloseInput{}); return err },
		"stock post":   func() error { _, err := s.PostStock(ctx, admin, []string{"mv1"}); return err },
		"claim paid": func() error {
			paidAt := time.Date(2026, 10, 3, 5, 0, 0, 0, time.UTC)
			st.claims = append(st.claims, domain.Claim{ID: "k1", Status: domain.ClaimSubmitted, CreatedAt: paidAt})
			_, err := s.MarkClaimPaid(ctx, admin, "k1", service.PaidInput{PaidOn: "2026-10-03"})
			return err
		},
		"confirm": func() error { _, err := s.Confirm(ctx, admin, "2026-10", "bank", true); return err },
	}
	for name, f := range writers {
		if err := f(); !errors.Is(err, domain.ErrMonthLocked) {
			t.Errorf("%s in a locked month: %v", name, err)
		}
	}
	// The open month still takes entries, and a reversal is dated now (open) even for a locked month's entry.
	if _, err := s.CreateEntry(ctx, admin, service.EntryInput{Memo: "December rent", Line: []domain.Line{{Account: "5300", Debit: 5}, {Account: "1120", Credit: 5}}}); err != nil {
		t.Errorf("open month: %v", err)
	}
	if _, err := s.Reverse(ctx, admin, "manual:rent"); err != nil {
		t.Errorf("reversal in the open month: %v", err)
	}
}

func ptr[T any](v T) *T { return &v }

func TestStockPostingAndValue(t *testing.T) {
	inv := fakeInv{
		value: domain.StockValue{Total: 48250000, Products: 142, Batches: 231, WithoutCost: 3,
			ByGroup:        []domain.GroupValue{{Group: "Controlled drugs", Amount: 6800000}, {Group: "Antibiotics", Amount: 14200000}},
			ExpiringAmount: 2100000, ExpiringProducts: 7, Within30: 3},
		moves: []domain.Movement{
			{ID: "mv-1", Date: "2026-11-20", Product: "Amoxicillin 500 mg", Batch: "B2210", Qty: -4, UnitCost: cost(1200)},
			{ID: "mv-2", Date: "2026-11-21", Product: "Paracetamol", Batch: "B1", Qty: 3, UnitCost: cost(500)},
			{ID: "mv-3", Date: "2026-11-22", Product: "Gauze", Batch: "B2", Qty: -2, UnitCost: nil},
		},
		signed: true, signedText: "Witnessed count on every day.",
	}
	s, st, _, r := setup(service.WithInventory(inv))
	ctx := context.Background()
	st.entries = append(st.entries,
		domain.Entry{ID: "manual:in", At: now.Add(-48 * time.Hour), Source: "manual", Memo: "Stock in", Lines: []domain.Line{{Account: "1300", Debit: 48800000}, {Account: "3000", Credit: 48800000}}},
		domain.Entry{ID: "manual:cogs", At: now.Add(-24 * time.Hour), Source: "manual", Memo: "COGS", Lines: []domain.Line{{Account: "5100", Debit: 300000}, {Account: "1300", Credit: 300000}}})

	pend, unv, err := s.UnpostedStock(ctx, finance, "", "")
	if err != nil || len(pend) != 2 || len(unv) != 1 || unv[0].ID != "mv-3" {
		t.Fatalf("unposted: %v %v %v", err, pend, unv)
	}
	v, err := s.InventoryValue(ctx, finance)
	if err != nil || v.Total != 48250000 || v.Books != 48500000 || v.CostPerDay != 10000 || v.DaysOfStock == nil || *v.DaysOfStock != 4825 {
		t.Fatalf("value: %v %+v", err, v)
	}
	// Pending value: -4800 + 1500 = -3300, so the unexplained rest is the difference less that.
	if v.Difference != -250000 || len(v.Explained) != 1 || v.Explained[0].Amount != -3300 || v.Unexplained != -250000+3300 {
		t.Errorf("reconciliation %+v", v)
	}
	if v.ByGroup[0].Group != "Antibiotics" || v.ByGroup[0].Share != 0.294 {
		t.Errorf("groups %+v", v.ByGroup)
	}

	if _, err := s.PostStock(ctx, admin, []string{"mv-3"}); code(err) != "unvalued_movement" {
		t.Errorf("unvalued: %v", err)
	}
	if _, err := s.PostStock(ctx, admin, []string{"nope"}); code(err) != "invalid_request" {
		t.Errorf("unknown: %v", err)
	}
	if _, err := s.PostStock(ctx, admin, nil); code(err) != "invalid_request" {
		t.Errorf("none: %v", err)
	}
	if _, err := s.PostStock(ctx, finance, []string{"mv-1"}); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("finance posts: %v", err)
	}
	e, err := s.PostStock(ctx, admin, []string{"mv-1", "mv-2"})
	if err != nil || e.Source != "stock_count" {
		t.Fatalf("post: %v %+v", err, e)
	}
	got := map[string][2]int64{}
	for _, l := range e.Lines {
		cur := got[l.Account]
		got[l.Account] = [2]int64{cur[0] + l.Debit, cur[1] + l.Credit}
	}
	if d, c := e.Sums(); d != c || got["5100"] != [2]int64{4800, 1500} || got["1300"] != [2]int64{1500, 4800} {
		t.Errorf("entry %+v", e.Lines)
	}
	// A movement is posted once.
	if _, err := s.PostStock(ctx, admin, []string{"mv-1"}); !errors.Is(err, domain.ErrAlreadyPosted) {
		t.Errorf("post twice: %v", err)
	}
	if pend, _, _ := s.UnpostedStock(ctx, finance, "", ""); len(pend) != 0 {
		t.Errorf("still pending: %v", pend)
	}
	if v, _ := s.InventoryValue(ctx, finance); len(v.Explained) != 0 {
		t.Errorf("explained after posting: %+v", v.Explained)
	}
	if r.actions[len(r.actions)-1] != "accounting.stock.post" {
		t.Errorf("audit %v", r.actions)
	}
	// The journal carries the entry under its source.
	if p, _ := s.Journal(ctx, finance, service.JournalQuery{From: "2026-11-29", To: "2026-11-29", Source: "stock_count"}); len(p.Entries) != 1 {
		t.Errorf("journal: %d", len(p.Entries))
	}

	// A facility without a pharmacy.
	plain, _, _, _ := setup()
	if _, err := plain.InventoryValue(ctx, finance); !errors.Is(err, domain.ErrNoPharmacy) {
		t.Errorf("no pharmacy value: %v", err)
	}
	if _, _, err := plain.UnpostedStock(ctx, finance, "", ""); !errors.Is(err, domain.ErrNoPharmacy) {
		t.Errorf("no pharmacy unposted: %v", err)
	}
	if _, err := plain.PostStock(ctx, admin, []string{"x"}); !errors.Is(err, domain.ErrNoPharmacy) {
		t.Errorf("no pharmacy post: %v", err)
	}
}

func TestStockChecksFollowThePharmacy(t *testing.T) {
	inv := fakeInv{moves: []domain.Movement{{ID: "mv-1", Date: "2026-10-10", Qty: -1, UnitCost: cost(10)}, {ID: "mv-2", Date: "2026-10-11", Qty: -1, UnitCost: cost(10)}}, signed: false, signedText: "Day 12 has no witnessed count."}
	s, _, _, _ := setup(service.WithClock(func() time.Time { return dec }), service.WithInventory(inv))
	v, err := s.Month(context.Background(), finance, "2026-10")
	if err != nil || state(v, "stock") != "open" || state(v, "controlled") != "open" {
		t.Fatalf("%v %+v", err, v.Checks)
	}
	for _, c := range v.Checks {
		if c.ID == "stock" && (c.Detail != "2 count differences not posted." || c.ActionTo != "/accounting/inventory-value") {
			t.Errorf("stock %+v", c)
		}
		if c.ID == "controlled" && c.Detail != "Day 12 has no witnessed count." {
			t.Errorf("controlled %+v", c)
		}
	}
	if _, err := s.PostStock(context.Background(), admin, []string{"mv-1", "mv-2"}); err != nil {
		t.Fatal(err)
	}
	if v, _ := s.Month(context.Background(), finance, "2026-10"); state(v, "stock") != "ready" {
		t.Errorf("after posting: %+v", v.Checks)
	}
}

func TestOpenDayBlocksTheDaysCheck(t *testing.T) {
	s, st, b, _ := setup(service.WithClock(func() time.Time { return dec }))
	octoberBooks(s, st, b)
	st.closes = map[string]domain.DayClose{}
	v, _ := s.Month(context.Background(), finance, "2026-10")
	if state(v, "days") != "open" || v.Checks[0].Detail != "1 of 1 days with takings are not closed." {
		t.Errorf("%+v", v.Checks[0])
	}
}
