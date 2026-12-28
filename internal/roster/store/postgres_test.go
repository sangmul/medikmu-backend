package store_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/platform/dbtest"
	"github.com/sangmul/medikmu-backend/internal/roster/domain"
	"github.com/sangmul/medikmu-backend/internal/roster/store"
)

type fixture struct {
	st         *store.Postgres
	fac, other string
	a, b, c    string // doctors
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping Postgres integration test")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("t_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		unlock := dbtest.Lock(ctx, t, url)
		_, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		unlock()
		admin.Close()
	})
	cfg, _ := pgxpool.ParseConfig(url)
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	cfg.MaxConns = 20
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	unlock := dbtest.Lock(ctx, t, url) // migrations (pg_trgm) must not run in parallel with other test processes
	files, _ := filepath.Glob("../../../migrations/*.up.sql")
	sort.Strings(files)
	for _, f := range files {
		sql, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("apply %s: %v", f, err)
		}
	}
	unlock()
	fx := fixture{st: store.New(pool)}
	for _, dst := range []*string{&fx.fac, &fx.other} {
		if err := pool.QueryRow(ctx, `INSERT INTO facilities (name, kind) VALUES ('Klinik', 'clinic') RETURNING id`).Scan(dst); err != nil {
			t.Fatal(err)
		}
	}
	for i, dst := range []*string{&fx.a, &fx.b, &fx.c} {
		if err := pool.QueryRow(ctx, `INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', $2) RETURNING id`, fmt.Sprintf("d%d@example.test", i), fmt.Sprintf("dr. %d", i)).Scan(dst); err != nil {
			t.Fatal(err)
		}
	}
	return fx
}

func (f fixture) shift(doc, date, shift, role string) domain.NewShift {
	return domain.NewShift{Date: date, Shift: shift, DoctorID: doc, Doctor: "dr. " + doc[:4], Role: role, CreatedBy: f.a}
}

func TestAddShiftRules(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if _, err := f.st.AddShift(ctx, f.fac, f.shift(f.a, "2026-10-21", domain.Night, domain.DoctorOnDuty)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.AddShift(ctx, f.fac, f.shift(f.a, "2026-10-21", domain.Night, domain.SurgeonOnCall)); !errors.Is(err, domain.ErrAlreadyOnShift) {
		t.Fatalf("same doctor, date and shift: %v", err)
	}
	if _, err := f.st.AddShift(ctx, f.fac, f.shift(f.a, "2026-10-22", domain.Morning, domain.DoctorOnDuty)); !errors.Is(err, domain.ErrRestRule) {
		t.Fatalf("morning after night: %v", err)
	}
	if _, err := f.st.AddShift(ctx, f.fac, f.shift(f.a, "2026-10-22", domain.Morning, domain.ClinicDoctor)); err != nil {
		t.Fatalf("the rest rule is for duty shifts only: %v", err)
	}
	if _, err := f.st.AddShift(ctx, f.fac, f.shift(f.a, "2026-10-22", domain.Afternoon, domain.DoctorOnDuty)); err != nil {
		t.Fatalf("afternoon after night: %v", err)
	}
	// The other direction: a night duty on the evening before a morning duty.
	if _, err := f.st.AddShift(ctx, f.fac, f.shift(f.b, "2026-10-25", domain.Morning, domain.DoctorOnDuty)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.AddShift(ctx, f.fac, f.shift(f.b, "2026-10-24", domain.Night, domain.DoctorOnDuty)); !errors.Is(err, domain.ErrRestRule) {
		t.Fatalf("night before morning: %v", err)
	}
	// Another facility has its own roster.
	if _, err := f.st.AddShift(ctx, f.other, f.shift(f.a, "2026-10-22", domain.Morning, domain.DoctorOnDuty)); err != nil {
		t.Fatalf("other facility: %v", err)
	}
}

func TestRestRuleRace(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok, rest := 0, 0
	for _, n := range []domain.NewShift{f.shift(f.a, "2026-10-21", domain.Night, domain.DoctorOnDuty), f.shift(f.a, "2026-10-22", domain.Morning, domain.DoctorOnDuty)} {
		wg.Add(1)
		go func(n domain.NewShift) {
			defer wg.Done()
			_, err := f.st.AddShift(ctx, f.fac, n)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				ok++
			case errors.Is(err, domain.ErrRestRule):
				rest++
			default:
				t.Errorf("unexpected: %v", err)
			}
		}(n)
	}
	wg.Wait()
	if ok != 1 || rest != 1 {
		t.Fatalf("ok=%d rest=%d: two racing admins must not both pass the rest rule", ok, rest)
	}
}

func TestRangeAndOnDuty(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	_, _ = f.st.AddShift(ctx, f.fac, f.shift(f.a, "2026-10-21", domain.Morning, domain.DoctorOnDuty))
	_, _ = f.st.AddShift(ctx, f.fac, f.shift(f.b, "2026-10-21", domain.Morning, domain.SurgeonOnCall))
	_, _ = f.st.AddShift(ctx, f.fac, f.shift(f.c, "2026-10-28", domain.Night, domain.DoctorOnDuty))
	shifts, swaps, err := f.st.Range(ctx, f.fac, "2026-10-19", "2026-10-25")
	if err != nil || len(shifts) != 2 || len(swaps) != 0 || shifts[0].Date != "2026-10-21" {
		t.Fatalf("range = %+v err=%v", shifts, err)
	}
	if docs, _ := f.st.DoctorsOn(ctx, f.fac, "2026-10-21", domain.Morning); len(docs) != 1 {
		t.Fatalf("on duty = %v: only doctor_on_duty counts", docs)
	}
	if docs, _ := f.st.DoctorsOn(ctx, f.other, "2026-10-21", domain.Morning); len(docs) != 0 {
		t.Fatalf("other facility = %v", docs)
	}
	if on, _ := f.st.OnShift(ctx, f.fac, f.b, "2026-10-21", domain.Morning); !on {
		t.Fatal("b is on the morning shift")
	}
	if on, _ := f.st.OnShift(ctx, f.fac, f.b, "2026-10-21", domain.Night); on {
		t.Fatal("b is not on the night shift")
	}
	sh, _, _ := f.st.Range(ctx, f.fac, "2026-10-21", "2026-10-21")
	if err := f.st.DeleteShift(ctx, f.other, sh[0].ID); !errors.Is(err, domain.ErrShiftNotFound) {
		t.Fatalf("foreign delete: %v", err)
	}
	if err := f.st.DeleteShift(ctx, f.fac, sh[0].ID); err != nil {
		t.Fatal(err)
	}
}

func TestSwapFlow(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	_, _ = f.st.AddShift(ctx, f.fac, f.shift(f.a, "2026-10-22", domain.Night, domain.DoctorOnDuty))
	sw, err := f.st.CreateSwap(ctx, f.fac, domain.NewSwap{Kind: domain.KindSwap, RequesterID: f.a, Requester: "dr. A", CoverID: f.b, Cover: "dr. B", Date: "2026-10-22", Shift: domain.Night, Reason: "Family event", Status: domain.WaitingColleague})
	if err != nil || sw.Status != domain.WaitingColleague {
		t.Fatalf("create = %+v err=%v", sw, err)
	}
	if _, err := f.st.Decide(ctx, f.fac, sw.ID, true, "", f.c); !errors.Is(err, domain.ErrWaitingForColleague) {
		t.Fatalf("approve before agreement: %v", err)
	}
	if _, err := f.st.Agree(ctx, f.fac, sw.ID, f.c); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("someone else agreeing: %v", err)
	}
	if _, err := f.st.Agree(ctx, f.other, sw.ID, f.b); !errors.Is(err, domain.ErrSwapNotFound) {
		t.Fatalf("foreign facility: %v", err)
	}
	if got, err := f.st.Agree(ctx, f.fac, sw.ID, f.b); err != nil || got.Status != domain.Waiting {
		t.Fatalf("agree = %+v err=%v", got, err)
	}
	if _, err := f.st.Agree(ctx, f.fac, sw.ID, f.b); !errors.Is(err, domain.ErrBadTransition) {
		t.Fatalf("agree twice: %v", err)
	}
	done, err := f.st.Decide(ctx, f.fac, sw.ID, true, "OK", f.c)
	if err != nil || done.Status != domain.Approved || done.Note != "OK" {
		t.Fatalf("approve = %+v err=%v", done, err)
	}
	if docs, _ := f.st.DoctorsOn(ctx, f.fac, "2026-10-22", domain.Night); len(docs) != 1 || docs[0] != "dr. B" {
		t.Fatalf("the shift moved to the cover: %v", docs)
	}
	if _, err := f.st.Decide(ctx, f.fac, sw.ID, false, "", f.c); !errors.Is(err, domain.ErrRequestClosed) {
		t.Fatalf("decide twice: %v", err)
	}
}

func TestSwapApprovalGuards(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	_, _ = f.st.AddShift(ctx, f.fac, f.shift(f.a, "2026-10-22", domain.Night, domain.ClinicDoctor))
	_, _ = f.st.AddShift(ctx, f.fac, f.shift(f.b, "2026-10-22", domain.Night, domain.ClinicDoctor))
	mk := func(req, cover string) domain.Swap {
		sw, err := f.st.CreateSwap(ctx, f.fac, domain.NewSwap{Kind: domain.KindSwap, RequesterID: req, Requester: "r", CoverID: cover, Cover: "c", Date: "2026-10-22", Shift: domain.Night, Reason: "Reason", Status: domain.Waiting})
		if err != nil {
			t.Fatal(err)
		}
		return sw
	}
	if _, err := f.st.Decide(ctx, f.fac, mk(f.a, f.b).ID, true, "", f.c); !errors.Is(err, domain.ErrCoverAlreadyOnShift) {
		t.Fatalf("cover already on the shift: %v", err)
	}
	if _, err := f.st.Decide(ctx, f.fac, mk(f.c, f.b).ID, true, "", f.c); !errors.Is(err, domain.ErrRequesterNotOnShift) {
		t.Fatalf("requester not on the shift: %v", err)
	}
	// A refused request changes nothing.
	if got, err := f.st.Decide(ctx, f.fac, mk(f.a, f.c).ID, false, "No cover", f.c); err != nil || got.Status != domain.Declined {
		t.Fatalf("decline = %+v err=%v", got, err)
	}
	if docs, _ := f.st.DoctorsOn(ctx, f.fac, "2026-10-22", domain.Night); len(docs) != 0 {
		t.Fatalf("clinic_doctor is not on duty: %v", docs)
	}
}

func TestDayOffReassignsOrOpensShifts(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	_, _ = f.st.AddShift(ctx, f.fac, f.shift(f.a, "2026-10-23", domain.Morning, domain.DoctorOnDuty))
	_, _ = f.st.AddShift(ctx, f.fac, f.shift(f.a, "2026-10-23", domain.Afternoon, domain.DoctorOnDuty))
	_, _ = f.st.AddShift(ctx, f.fac, f.shift(f.b, "2026-10-23", domain.Afternoon, domain.ClinicDoctor))
	off, _ := f.st.CreateSwap(ctx, f.fac, domain.NewSwap{Kind: domain.KindOff, RequesterID: f.a, Requester: "dr. A", CoverID: f.b, Cover: "dr. B", Date: "2026-10-23", Reason: "Sick", Status: domain.WaitingColleague})
	_, _ = f.st.Agree(ctx, f.fac, off.ID, f.b)
	if _, err := f.st.Decide(ctx, f.fac, off.ID, true, "", f.c); err != nil {
		t.Fatal(err)
	}
	shifts, _, _ := f.st.Range(ctx, f.fac, "2026-10-23", "2026-10-23")
	// The morning moves to b; b already covers the afternoon, so a's afternoon row is dropped.
	if len(shifts) != 2 {
		t.Fatalf("shifts = %+v", shifts)
	}
	for _, s := range shifts {
		if s.DoctorID != f.b {
			t.Fatalf("a still holds a shift: %+v", s)
		}
	}
	// A day off without a cover leaves the shifts open.
	_, _ = f.st.AddShift(ctx, f.fac, f.shift(f.c, "2026-10-24", domain.Night, domain.DoctorOnDuty))
	off2, _ := f.st.CreateSwap(ctx, f.fac, domain.NewSwap{Kind: domain.KindOff, RequesterID: f.c, Requester: "dr. C", Date: "2026-10-24", Reason: "Sick", Status: domain.Waiting})
	if _, err := f.st.Decide(ctx, f.fac, off2.ID, true, "", f.a); err != nil {
		t.Fatal(err)
	}
	if docs, _ := f.st.DoctorsOn(ctx, f.fac, "2026-10-24", domain.Night); len(docs) != 0 {
		t.Fatalf("the night is open again: %v", docs)
	}
}
