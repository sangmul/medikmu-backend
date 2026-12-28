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
	"github.com/sangmul/medikmu-backend/internal/radiology/domain"
	"github.com/sangmul/medikmu-backend/internal/radiology/store"
)

type fixture struct {
	st    *store.Postgres
	pool  *pgxpool.Pool
	fac   string
	other string
	doc   string
	adm   string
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
	fx := fixture{st: store.New(pool), pool: pool}
	for _, dst := range []*string{&fx.fac, &fx.other} {
		if err := pool.QueryRow(ctx, `INSERT INTO facilities (name, kind) VALUES ('Klinik', 'clinic') RETURNING id`).Scan(dst); err != nil {
			t.Fatal(err)
		}
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (email, password_hash, full_name) VALUES ('dr@example.test', 'x', 'dr. Rina') RETURNING id`).Scan(&fx.doc); err != nil {
		t.Fatal(err)
	}
	// A stay needs a bed; the radiology store only needs the row to point to.
	var bed string
	if err := pool.QueryRow(ctx, `INSERT INTO beds (facility_id, name, ward, ordinal) VALUES ($1, 'A-01', 'A', 0) RETURNING id`, fx.fac).Scan(&bed); err != nil {
		t.Fatalf("bed: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO admissions (facility_id, number, name, age_label, sex, admitted_at, source, diagnosis, doctor_user_id, doctor_name, bed_id, bed_name, bed_ward, admitted_by_name, status)
		VALUES ($1, 'RI-26-001', 'Aisyah', '4 years', 'F', now(), 'direct', 'Dengue', $2, 'dr. Rina', $3, 'A-01', 'A', 'Ns. Wulan', 'admitted') RETURNING id`, fx.fac, fx.doc, bed).Scan(&fx.adm); err != nil {
		t.Fatalf("admission: %v", err)
	}
	return fx
}

func (f fixture) order(exam string, status string, at time.Time) domain.NewOrder {
	e, _ := domain.ExamByCode(exam)
	return domain.NewOrder{AdmissionID: f.adm, PatientName: "Aisyah", Bed: "A-01", Exam: e, Reason: "Cough", OrderedByID: f.doc, OrderedBy: "dr. Rina", OrderedAt: at, Status: status}
}

func TestOrderLifecycle(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	now := time.Date(2026, 10, 21, 8, 0, 0, 0, time.UTC)
	o, err := f.st.Create(ctx, f.fac, f.order("chest_xray", domain.StatusOrdered, now))
	if err != nil || o.Status != domain.StatusOrdered || o.Bed != "A-01" || o.Report != nil {
		t.Fatalf("create = %+v err=%v", o, err)
	}
	if _, err := f.st.Report(ctx, f.fac, o.ID, domain.Report{Text: "No consolidation. Heart size normal.", By: "dr. Rina", At: now}); !errors.Is(err, domain.ErrImageNotTaken) {
		t.Fatalf("report before the image: %v", err)
	}
	if _, err := f.st.Resend(ctx, f.fac, o.ID, now); !errors.Is(err, domain.ErrBadTransition) {
		t.Fatalf("resend before take: %v", err)
	}
	taken, err := f.st.Take(ctx, f.fac, o.ID, now.Add(time.Hour))
	if err != nil || taken.Status != domain.StatusWaiting || taken.SentAt == nil || !taken.SentAt.Equal(now.Add(time.Hour)) {
		t.Fatalf("take = %+v err=%v", taken, err)
	}
	if _, err := f.st.Take(ctx, f.fac, o.ID, now); !errors.Is(err, domain.ErrAlreadyTaken) {
		t.Fatalf("take twice: %v", err)
	}
	re, err := f.st.Resend(ctx, f.fac, o.ID, now.Add(2*time.Hour))
	if err != nil || !re.SentAt.Equal(now.Add(2*time.Hour)) {
		t.Fatalf("resend = %+v err=%v", re, err)
	}
	rep, err := f.st.Report(ctx, f.fac, o.ID, domain.Report{Text: "Large right effusion.", By: "dr. Rina", At: now.Add(2*time.Hour + 40*time.Minute), Critical: true, PhonedTo: "Ns. Wulan"})
	if err != nil || rep.Status != domain.StatusReported || rep.Report == nil || !rep.Report.Critical || rep.Report.PhonedTo != "Ns. Wulan" {
		t.Fatalf("report = %+v err=%v", rep, err)
	}
	if _, err := f.st.Report(ctx, f.fac, o.ID, domain.Report{Text: "Again again again", By: "x", At: now}); !errors.Is(err, domain.ErrAlreadyReported) {
		t.Fatalf("report twice: %v", err)
	}
	if _, err := f.st.Resend(ctx, f.fac, o.ID, now); !errors.Is(err, domain.ErrBadTransition) {
		t.Fatalf("resend after report: %v", err)
	}
	sum, err := f.st.Summary(ctx, f.fac, now.Add(3*time.Hour), time.UTC)
	if err != nil || sum.ReportedToday != 1 || sum.CriticalToday != 1 || sum.AvgReportMinutes != 40 || sum.Waiting != 0 || sum.LongestWaiting != nil || sum.Today != 1 || sum.Done != 1 {
		t.Fatalf("summary = %+v err=%v", sum, err)
	}
}

func TestDuplicateExamIsRaceFree(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	now := time.Date(2026, 10, 21, 8, 0, 0, 0, time.UTC)
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok, dup := 0, 0
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := f.st.Create(ctx, f.fac, f.order("abdominal_us", domain.StatusOrdered, now))
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				ok++
			case errors.Is(err, domain.ErrDuplicateExam):
				dup++
			default:
				t.Errorf("unexpected: %v", err)
			}
		}()
	}
	wg.Wait()
	if ok != 1 || dup != 5 {
		t.Fatalf("ok=%d dup=%d", ok, dup)
	}
	// Another exam, another day, and a reported exam do not collide.
	if _, err := f.st.Create(ctx, f.fac, f.order("chest_xray", domain.StatusOrdered, now)); err != nil {
		t.Fatalf("other exam: %v", err)
	}
	if _, err := f.st.Create(ctx, f.fac, f.order("abdominal_us", domain.StatusOrdered, now.Add(48*time.Hour))); err != nil {
		t.Fatalf("other day: %v", err)
	}
}

func TestTakeRaceTakesOnce(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	now := time.Now()
	o, _ := f.st.Create(ctx, f.fac, f.order("chest_xray", domain.StatusOrdered, now))
	var wg sync.WaitGroup
	var mu sync.Mutex
	won, lost := 0, 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := f.st.Take(ctx, f.fac, o.ID, now)
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				won++
			} else if errors.Is(err, domain.ErrAlreadyTaken) {
				lost++
			} else {
				t.Errorf("unexpected: %v", err)
			}
		}()
	}
	wg.Wait()
	if won != 1 || lost != 7 {
		t.Fatalf("won=%d lost=%d", won, lost)
	}
}

func TestListFiltersIsolationAndSummary(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	now := time.Date(2026, 10, 21, 8, 0, 0, 0, time.UTC)
	sched := now.Add(24 * time.Hour)
	a, _ := f.st.Create(ctx, f.fac, f.order("chest_xray", domain.StatusOrdered, now))
	n2 := f.order("abdominal_us", domain.StatusScheduled, now.Add(time.Minute))
	n2.ScheduledAt = &sched
	b, _ := f.st.Create(ctx, f.fac, n2)
	_, _ = f.st.Take(ctx, f.fac, a.ID, now.Add(time.Hour))
	if _, err := f.st.Get(ctx, f.other, a.ID); !errors.Is(err, domain.ErrOrderNotFound) {
		t.Fatalf("foreign get: %v", err)
	}
	if _, err := f.st.Take(ctx, f.other, b.ID, now); !errors.Is(err, domain.ErrOrderNotFound) {
		t.Fatalf("foreign take: %v", err)
	}
	if l, _, _ := f.st.List(ctx, f.other, domain.Filter{Limit: 10}, time.UTC); len(l) != 0 {
		t.Fatalf("foreign list: %d", len(l))
	}
	tests := []struct {
		name string
		f    domain.Filter
		want int
	}{
		{"all", domain.Filter{}, 2},
		{"waiting", domain.Filter{Status: domain.StatusWaiting}, 1},
		{"xray", domain.Filter{Modality: domain.Xray}, 1},
		{"ultrasound", domain.Filter{Modality: domain.Ultrasound}, 1},
		{"by scheduled date", domain.Filter{Date: "2026-10-22"}, 1},
		{"by order date", domain.Filter{Date: "2026-10-21"}, 1},
		{"search exam", domain.Filter{Q: "ultra"}, 1},
		{"search patient", domain.Filter{Q: "aisy"}, 2},
		{"wildcard is literal", domain.Filter{Q: "%"}, 0},
	}
	for _, tc := range tests {
		tc.f.Limit = 10
		got, _, err := f.st.List(ctx, f.fac, tc.f, time.UTC)
		if err != nil || len(got) != tc.want {
			t.Errorf("%s: %d orders, want %d (err=%v)", tc.name, len(got), tc.want, err)
		}
	}
	page, next, _ := f.st.List(ctx, f.fac, domain.Filter{Limit: 1}, time.UTC)
	if len(page) != 1 || next == "" || page[0].ID != b.ID {
		t.Fatalf("page = %+v next=%q", page, next)
	}
	sum, _ := f.st.Summary(ctx, f.fac, now.Add(3*time.Hour), time.UTC)
	if sum.Today != 1 || sum.Done != 1 || sum.Waiting != 1 || sum.LongestWaiting == nil || sum.LongestWaiting.ID != a.ID || sum.LongestWaiting.Minutes != 120 {
		t.Fatalf("summary = %+v", sum)
	}
}
