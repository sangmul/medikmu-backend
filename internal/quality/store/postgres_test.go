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
	"github.com/sangmul/medikmu-backend/internal/quality/domain"
	"github.com/sangmul/medikmu-backend/internal/quality/store"
)

type env struct {
	st         *store.Postgres
	pool       *pgxpool.Pool
	facA, facB string
	patA, user string
}

func newEnv(t *testing.T) env {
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
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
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
	e := env{st: store.New(pool), pool: pool}
	one := func(dst *string, q string, args ...any) {
		if err := pool.QueryRow(ctx, q, args...).Scan(dst); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	one(&e.facA, `INSERT INTO facilities (name, kind) VALUES ('A', 'clinic') RETURNING id::text`)
	one(&e.facB, `INSERT INTO facilities (name, kind) VALUES ('B', 'clinic') RETURNING id::text`)
	one(&e.user, `INSERT INTO users (email, full_name, password_hash) VALUES ('n@example.test', 'Ns. Dewi', 'x') RETURNING id::text`)
	one(&e.patA, `INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, consent_at)
		VALUES ($1, 'MRN-1', 'Rendra Wijaya', 'M', '2020-09-14', '081200000001', 'private', now()) RETURNING id::text`, e.facA)
	return e
}

func (e env) incident(date, grade string) domain.Incident {
	due, _ := domain.DueDate(date, grade)
	return domain.Incident{FacilityID: e.facA, Date: date, Time: "14:30", ReportedAt: time.Now().UTC(), ReportedBy: domain.Person{ID: e.user}, Type: "KNC", Category: "Medication",
		Grade: grade, Location: "Room 2", PatientID: e.patA, Description: "Something happened here.", ImmediateAction: "None", DueDate: due}
}

func TestIncidentNumbersAreGapFreeUnderConcurrency(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	const n = 25
	numbers := make([]string, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			in := e.incident("2026-11-28", "blue")
			if i%5 == 0 {
				in.Date = "2025-12-30" // another year has its own counter
			}
			got, err := e.st.InsertIncident(ctx, in)
			if err != nil {
				t.Error(err)
				return
			}
			numbers[i] = got.Number
		}()
	}
	wg.Wait()
	seen := map[string]bool{}
	for _, nr := range numbers {
		if seen[nr] {
			t.Fatalf("duplicate number %s", nr)
		}
		seen[nr] = true
	}
	for i := 1; i <= 20; i++ {
		if !seen[fmt.Sprintf("INS-2026-%04d", i)] {
			t.Fatalf("gap: INS-2026-%04d missing in %v", i, numbers)
		}
	}
	for i := 1; i <= 5; i++ {
		if !seen[fmt.Sprintf("INS-2025-%04d", i)] {
			t.Fatalf("gap: INS-2025-%04d missing", i)
		}
	}
	// A failed insert must not burn a number.
	bad := e.incident("2026-11-28", "blue")
	bad.Type = "KPC" // violates the KPC-names-no-patient check
	if _, err := e.st.InsertIncident(ctx, bad); err == nil {
		t.Fatal("KPC with a patient must be rejected by the database")
	}
	next, err := e.st.InsertIncident(ctx, e.incident("2026-11-28", "blue"))
	if err != nil || next.Number != "INS-2026-0021" {
		t.Fatalf("after a failed insert: %v %v", next.Number, err)
	}
}

func TestIncidentWorkflowAndImmutability(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	inc, err := e.st.InsertIncident(ctx, e.incident("2026-11-28", "yellow"))
	if err != nil || inc.Status != "reported" || inc.PatientName != "Rendra Wijaya" || inc.ReportedBy.Name != "Ns. Dewi" || inc.DueDate != "2027-01-12" {
		t.Fatalf("insert: %+v %v", inc, err)
	}
	if _, err := e.st.CloseIncident(ctx, e.facA, inc.ID, e.user, "root", "fix", time.Now()); !errors.Is(err, domain.ErrReviewNotStarted) {
		t.Fatalf("close before review: %v", err)
	}
	if _, err := e.st.StartReview(ctx, e.facB, inc.ID, e.user, time.Now()); !errors.Is(err, domain.ErrIncidentNotFound) {
		t.Fatalf("other facility: %v", err)
	}
	started, err := e.st.StartReview(ctx, e.facA, inc.ID, e.user, time.Now())
	if err != nil || started.Status != "investigating" || started.InvestigationStartedAt == nil || started.InvestigationBy != "Ns. Dewi" {
		t.Fatalf("start: %+v %v", started, err)
	}
	if _, err := e.st.StartReview(ctx, e.facA, inc.ID, e.user, time.Now()); !errors.Is(err, domain.ErrReviewAlreadyStarted) {
		t.Fatalf("second start: %v", err)
	}
	closed, err := e.st.CloseIncident(ctx, e.facA, inc.ID, e.user, "root cause", "corrective", time.Now())
	if err != nil || closed.Status != "closed" || closed.RootCause != "root cause" {
		t.Fatalf("close: %+v %v", closed, err)
	}
	if _, err := e.st.CloseIncident(ctx, e.facA, inc.ID, e.user, "again", "again", time.Now()); !errors.Is(err, domain.ErrAlreadyClosed) {
		t.Fatalf("second close: %v", err)
	}
	if _, err := e.st.StartReview(ctx, e.facA, inc.ID, e.user, time.Now()); !errors.Is(err, domain.ErrReviewAlreadyStarted) {
		t.Fatalf("start after close: %v", err)
	}
	for _, q := range []string{
		`UPDATE incidents SET description = 'rewritten' WHERE id = $1`,
		`UPDATE incidents SET root_cause = 'rewritten' WHERE id = $1`,
		`UPDATE incidents SET status = 'reported' WHERE id = $1`,
		`DELETE FROM incidents WHERE id = $1`,
	} {
		if _, err := e.pool.Exec(ctx, q, inc.ID); err == nil {
			t.Errorf("%q must be rejected on a closed incident", q)
		}
	}
	open, err := e.st.InsertIncident(ctx, e.incident("2026-11-28", "blue"))
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`UPDATE incidents SET description = 'rewritten' WHERE id = $1`,
		`UPDATE incidents SET grade = 'red' WHERE id = $1`,
		`UPDATE incidents SET status = 'closed' WHERE id = $1`, // skipping the review
		`DELETE FROM incidents WHERE id = $1`,
	} {
		if _, err := e.pool.Exec(ctx, q, open.ID); err == nil {
			t.Errorf("%q must be rejected on an open incident", q)
		}
	}
}

func TestIncidentListFiltersCountsAndIsolation(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a, _ := e.st.InsertIncident(ctx, e.incident("2026-11-01", "blue"))  // due 2026-11-08
	b, _ := e.st.InsertIncident(ctx, e.incident("2026-11-20", "green")) // due 2026-11-27
	c, _ := e.st.InsertIncident(ctx, e.incident("2026-11-25", "red"))   // due 2027-01-09
	if _, err := e.st.StartReview(ctx, e.facA, b.ID, e.user, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.StartReview(ctx, e.facA, c.ID, e.user, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.CloseIncident(ctx, e.facA, c.ID, e.user, "root", "action", time.Now()); err != nil {
		t.Fatal(err)
	}
	today := "2026-11-29"
	list := func(f domain.IncidentFilter) domain.IncidentPage {
		f.Today = today
		p, err := e.st.ListIncidents(ctx, e.facA, f)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	all := list(domain.IncidentFilter{})
	if len(all.Incidents) != 3 || all.Incidents[0].ID != c.ID {
		t.Fatalf("newest incident date first: %d", len(all.Incidents))
	}
	if all.Counts != (domain.IncidentCounts{Reported: 1, Investigating: 1, Closed: 1, Overdue: 2}) {
		t.Fatalf("counts: %+v", all.Counts)
	}
	if got := list(domain.IncidentFilter{Status: "overdue"}); len(got.Incidents) != 2 {
		t.Fatalf("overdue: %d", len(got.Incidents))
	}
	if got := list(domain.IncidentFilter{Status: "open"}); len(got.Incidents) != 2 {
		t.Fatalf("open: %d", len(got.Incidents))
	}
	// Counts ignore the status filter but respect the others.
	if got := list(domain.IncidentFilter{Status: "closed", Grade: "blue"}); len(got.Incidents) != 0 || got.Counts.Reported != 1 || got.Counts.Closed != 0 {
		t.Fatalf("closed+blue: %+v", got)
	}
	if got := list(domain.IncidentFilter{From: "2026-11-10", To: "2026-11-22"}); len(got.Incidents) != 1 || got.Incidents[0].ID != b.ID {
		t.Fatalf("date range: %d", len(got.Incidents))
	}
	if got := list(domain.IncidentFilter{Query: a.Number}); len(got.Incidents) != 1 || got.Incidents[0].ID != a.ID {
		t.Fatalf("number query: %d", len(got.Incidents))
	}
	if got := list(domain.IncidentFilter{Query: "%"}); len(got.Incidents) != 0 {
		t.Fatalf("wildcards are literal: %d", len(got.Incidents))
	}
	p1 := list(domain.IncidentFilter{Limit: 2})
	p2 := list(domain.IncidentFilter{Limit: 2, Cursor: p1.Next})
	if len(p1.Incidents) != 2 || p1.Next == "" || len(p2.Incidents) != 1 || p2.Next != "" || p2.Incidents[0].ID != a.ID {
		t.Fatalf("paging: %d %q %d", len(p1.Incidents), p1.Next, len(p2.Incidents))
	}
	if _, err := e.st.ListIncidents(ctx, e.facA, domain.IncidentFilter{Cursor: "junk", Today: today}); !errors.Is(err, domain.ErrBadCursor) {
		t.Fatalf("bad cursor: %v", err)
	}
	if other, _ := e.st.ListIncidents(ctx, e.facB, domain.IncidentFilter{Today: today}); len(other.Incidents) != 0 || other.Counts.Reported != 0 {
		t.Fatal("facility B sees facility A's incidents")
	}
	if _, err := e.st.IncidentByID(ctx, e.facB, a.ID); !errors.Is(err, domain.ErrIncidentNotFound) {
		t.Fatalf("by id: %v", err)
	}
	open, overdue, err := e.st.OpenIncidentCounts(ctx, e.facA, today)
	if err != nil || open != 2 || overdue != 2 {
		t.Fatalf("open counts: %d %d %v", open, overdue, err)
	}
}

func TestHandHygieneMonthRateUsesTotals(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	add := func(date, unit string, observed, compliant int) {
		if _, err := e.st.InsertHygiene(ctx, domain.HandHygieneAudit{FacilityID: e.facA, Date: date, Unit: unit, Observer: "Ns. Dewi", Observed: observed, Compliant: compliant, RecordedAt: time.Now().UTC()}, e.user); err != nil {
			t.Fatal(err)
		}
	}
	add("2026-11-05", "Registration", 1, 1)     // 100%
	add("2026-11-06", "Consulting room", 99, 0) // 0%
	add("2026-10-31", "Registration", 50, 50)   // another month
	m, err := e.st.HygieneMonth(ctx, e.facA, "2026-11", "")
	if err != nil || m.Observed != 100 || m.Compliant != 1 || domain.Rate(m.Compliant, m.Observed) != 1 {
		t.Fatalf("month: %+v %v", m, err)
	}
	if m, _ := e.st.HygieneMonth(ctx, e.facA, "2026-11", "Registration"); m.Observed != 1 {
		t.Fatalf("unit filter: %+v", m)
	}
	if m, _ := e.st.HygieneMonth(ctx, e.facB, "2026-11", ""); m.Observed != 0 {
		t.Fatal("facility B sees facility A's rounds")
	}
	list, _, err := e.st.ListHygiene(ctx, e.facA, domain.HygieneFilter{From: "2026-11-01"})
	if err != nil || len(list) != 2 || list[0].Date != "2026-11-06" {
		t.Fatalf("list: %+v %v", list, err)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE hand_hygiene_audits SET compliant = 0`); err == nil {
		t.Error("rounds are append-only")
	}
	if _, err := e.pool.Exec(ctx, `DELETE FROM hand_hygiene_audits`); err == nil {
		t.Error("rounds cannot be deleted")
	}
	if _, err := e.st.InsertHygiene(ctx, domain.HandHygieneAudit{FacilityID: e.facA, Date: "2026-11-06", Unit: "Dental", Observer: "x", Observed: 5, Compliant: 6, RecordedAt: time.Now()}, e.user); err == nil {
		t.Error("compliant above observed must be rejected by the database")
	}
}

func TestWasteOverdueHandoverAndIsolation(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	add := func(date, cat string, kg float64) domain.WasteEntry {
		w, err := e.st.InsertWaste(ctx, domain.WasteEntry{FacilityID: e.facA, Date: date, Category: cat, KG: kg, StoredAt: "Locked bin", RecordedAt: time.Now().UTC()}, e.user)
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	onLimit := add("2026-11-27", "infectious", 3.5)   // 2 days on 2026-11-29: not overdue
	late := add("2026-11-26", "sharps", 1.25)         // 3 days: overdue
	pharma := add("2026-09-01", "pharmaceutical", 10) // 89 days: not overdue
	if onLimit.RecordedBy != "Ns. Dewi" || onLimit.KG != 3.5 {
		t.Fatalf("insert: %+v", onLimit)
	}
	today := "2026-11-29"
	page, err := e.st.ListWaste(ctx, e.facA, domain.WasteFilter{Today: today})
	if err != nil || len(page.Entries) != 3 || page.StoredKG != 14.75 || page.OverdueCount != 1 {
		t.Fatalf("totals: %+v %v", page, err)
	}
	if got, _ := e.st.ListWaste(ctx, e.facA, domain.WasteFilter{Today: today, Status: "overdue"}); len(got.Entries) != 1 || got.Entries[0].ID != late.ID {
		t.Fatalf("overdue filter: %+v", got.Entries)
	}
	if n, _ := e.st.OverdueWasteCount(ctx, e.facA, today); n != 1 {
		t.Fatalf("overdue count: %d", n)
	}
	if n, _ := e.st.OverdueWasteCount(ctx, e.facA, "2026-11-30"); n != 2 {
		t.Fatalf("a day later: %d", n)
	}
	if _, err := e.st.HandOver(ctx, e.facB, late.ID, e.user, domain.Handover{Date: "2026-11-29", Transporter: "T", Manifest: "M"}); !errors.Is(err, domain.ErrEntryNotFound) {
		t.Fatalf("other facility: %v", err)
	}
	if _, err := e.st.HandOver(ctx, e.facA, late.ID, e.user, domain.Handover{Date: "2026-11-25", Transporter: "T", Manifest: "M"}); !errors.Is(err, domain.ErrBeforeStorage) {
		t.Fatalf("before storage: %v", err)
	}
	done, err := e.st.HandOver(ctx, e.facA, late.ID, e.user, domain.Handover{Date: "2026-11-29", Transporter: "PT Medivest", Manifest: "MNF-1"})
	if err != nil || done.Handover == nil || done.Handover.By != "Ns. Dewi" || done.Handover.Transporter != "PT Medivest" {
		t.Fatalf("handover: %+v %v", done, err)
	}
	if _, err := e.st.HandOver(ctx, e.facA, late.ID, e.user, domain.Handover{Date: "2026-11-29", Transporter: "T", Manifest: "M"}); !errors.Is(err, domain.ErrAlreadyHandedOver) {
		t.Fatalf("second handover: %v", err)
	}
	after, _ := e.st.ListWaste(ctx, e.facA, domain.WasteFilter{Today: today})
	if after.StoredKG != 13.5 || after.OverdueCount != 0 {
		t.Fatalf("after handover: %+v", after)
	}
	if got, _ := e.st.ListWaste(ctx, e.facA, domain.WasteFilter{Today: today, Status: "handed_over"}); len(got.Entries) != 1 {
		t.Fatalf("handed over filter: %d", len(got.Entries))
	}
	if other, _ := e.st.ListWaste(ctx, e.facB, domain.WasteFilter{Today: today}); len(other.Entries) != 0 || other.StoredKG != 0 {
		t.Fatal("facility B sees facility A's waste")
	}
	for _, q := range []string{
		`UPDATE waste_entries SET kg = 1 WHERE id = $1`,
		`DELETE FROM waste_entries WHERE id = $1`,
	} {
		if _, err := e.pool.Exec(ctx, q, pharma.ID); err == nil {
			t.Errorf("%q must be rejected", q)
		}
	}
	if _, err := e.pool.Exec(ctx, `UPDATE waste_entries SET kg = 1 WHERE id = $1`, late.ID); err == nil {
		t.Error("a handed-over entry cannot change")
	}
}
