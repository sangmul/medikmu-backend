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

	"github.com/sangmul/medikmu-backend/internal/labs/domain"
	"github.com/sangmul/medikmu-backend/internal/labs/store"
	"github.com/sangmul/medikmu-backend/internal/platform/dbtest"
)

type fixture struct {
	st             *store.Postgres
	pool           *pgxpool.Pool
	facA, facB     string
	doc            string
	patA, patB     string
	visitA, visitB string
}

// newFixture runs against a real Postgres (TEST_DATABASE_URL) in a throwaway schema with every migration applied.
// maxConns sizes the pool: concurrency tests use 2 to expose a transaction that also asks the pool for a connection.
func newFixture(t *testing.T, maxConns int32) *fixture {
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
	unlock := dbtest.Lock(ctx, t, url) // migrations (pg_trgm) must not run in parallel with other test processes
	files, err := filepath.Glob("../../../migrations/*.up.sql")
	if err != nil || len(files) == 0 {
		t.Fatalf("no migrations found: %v", err)
	}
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
	pool.Close()
	cfg.MaxConns = maxConns
	pool, err = pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	f := &fixture{st: store.New(pool), pool: pool}
	one := func(dst *string, q string, args ...any) {
		t.Helper()
		if err := pool.QueryRow(ctx, q, args...).Scan(dst); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	one(&f.facA, `INSERT INTO facilities (name, kind) VALUES ('Klinik A', 'clinic') RETURNING id::text`)
	one(&f.facB, `INSERT INTO facilities (name, kind) VALUES ('Klinik B', 'clinic') RETURNING id::text`)
	one(&f.doc, `INSERT INTO users (email, password_hash, full_name) VALUES ('dok@a.test', 'x', 'dr. Anindya') RETURNING id::text`)
	patient := func(dst *string, fac, mrn, name string) {
		one(dst, `INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, consent_at)
			VALUES ($1, $2, $3, 'F', '2024-07-14', '0812', 'private', now()) RETURNING id::text`, fac, mrn, name)
	}
	patient(&f.patA, f.facA, "RM-1", "Salsabila")
	patient(&f.patB, f.facB, "RM-1", "Bob")
	visit := func(dst *string, fac, pat string) {
		one(dst, `INSERT INTO appointments (facility_id, doctor_user_id, patient_id, starts_at, minutes, status)
			VALUES ($1, $2, $3, '2026-12-01T02:00:00Z', 30, 'in_room') RETURNING id::text`, fac, f.doc, pat)
	}
	visit(&f.visitA, f.facA, f.patA)
	visit(&f.visitB, f.facB, f.patB)
	return f
}

func (f *fixture) tests(t *testing.T, fac string, codes ...string) []domain.Test {
	t.Helper()
	m, err := f.st.TestsByCode(t.Context(), fac, codes)
	if err != nil {
		t.Fatal(err)
	}
	var out []domain.Test
	for _, c := range codes {
		out = append(out, m[c])
	}
	return out
}

func (f *fixture) order(t *testing.T, pat, visit string, at time.Time, codes ...string) domain.NewOrder {
	t.Helper()
	return domain.NewOrder{PatientID: pat, VisitID: visit, OrderedBy: f.doc, Priority: "routine", Destination: "internal", WaitForVisit: visit != "",
		Reason: "check", Tests: f.tests(t, f.facA, codes...), At: at}
}

var t0 = time.Date(2026, 12, 2, 3, 12, 0, 0, time.UTC)

func TestSeededCatalog(t *testing.T) {
	f := newFixture(t, 20)
	ctx := t.Context()
	all, err := f.st.Catalog(ctx, f.facA, "", 100)
	if err != nil || len(all) != 8 {
		t.Fatalf("catalog: %d %v", len(all), err)
	}
	cbc := all[0]
	if cbc.Code != "CBC" || cbc.Name != "Complete blood count" || cbc.Sample != "blood" || cbc.TATMinutes != 120 || !cbc.BPJSCovered || cbc.PriceIDR != 75000 ||
		len(cbc.Analytes) != 4 || cbc.Analytes[0].Code != "HGB" || cbc.Analytes[0].RefLow != 11 || cbc.Analytes[3].Code != "HCT" {
		t.Errorf("cbc: %+v", cbc)
	}
	byCode := map[string]domain.Test{}
	for _, x := range all {
		byCode[x.Code] = x
	}
	if len(byCode["DENGUE_NS1"].Analytes) != 0 || byCode["DENGUE_NS1"].Analytes == nil || byCode["CRP"].Label != "C-reactive protein (CRP)" ||
		!byCode["GLUCOSE"].FastingRequired || byCode["ALLERGEN_PANEL"].BPJSCovered || len(byCode["LFT"].Analytes) != 2 {
		t.Errorf("seed: %+v", byCode)
	}
	if got, _ := f.st.Catalog(ctx, f.facA, "c-reactive", 100); len(got) != 1 || got[0].Code != "CRP" {
		t.Errorf("search label: %v", got)
	}
	if got, _ := f.st.Catalog(ctx, f.facA, "100%", 100); len(got) != 0 {
		t.Errorf("wildcard matched: %v", got)
	}
	if got, _ := f.st.Catalog(ctx, f.facA, "", 3); len(got) != 3 {
		t.Errorf("limit: %d", len(got))
	}

	// Facility overrides: a price and a disabled test are per facility.
	if _, err := f.pool.Exec(ctx, `INSERT INTO facility_lab_tests (facility_id, test_code, enabled, price_idr) VALUES ($1, 'CBC', true, 99000), ($1, 'CRP', false, NULL)`, f.facA); err != nil {
		t.Fatal(err)
	}
	a, _ := f.st.Catalog(ctx, f.facA, "", 100)
	b, _ := f.st.Catalog(ctx, f.facB, "", 100)
	if len(a) != 7 || a[0].PriceIDR != 99000 || len(b) != 8 || b[0].PriceIDR != 75000 {
		t.Errorf("overrides: A %d %d, B %d %d", len(a), a[0].PriceIDR, len(b), b[0].PriceIDR)
	}
	if m, _ := f.st.TestsByCode(ctx, f.facA, []string{"CRP", "CBC", "NOPE"}); len(m) != 1 || m["CBC"].PriceIDR != 99000 {
		t.Errorf("by code: %v", m)
	}
}

func TestDestinations(t *testing.T) {
	f := newFixture(t, 20)
	ctx := t.Context()
	d, err := f.st.AddDestination(ctx, f.facA, f.doc, "Lab Medika Kemang", t0)
	if err != nil || d.ID == "" || d.Scope != "facility" {
		t.Fatalf("%+v %v", d, err)
	}
	if _, err := f.st.AddDestination(ctx, f.facA, f.doc, "LAB MEDIKA KEMANG", t0); !errors.Is(err, domain.ErrNameTaken) {
		t.Errorf("duplicate: %v", err)
	}
	if _, err := f.st.AddDestination(ctx, f.facB, f.doc, "LAB MEDIKA KEMANG", t0); err != nil {
		t.Errorf("same name in another facility: %v", err)
	}
	if got, _ := f.st.Destinations(ctx, f.facA); len(got) != 1 || got[0].Name != "Lab Medika Kemang" {
		t.Errorf("list: %v", got)
	}
}

func TestOrderLifecycle(t *testing.T) {
	f := newFixture(t, 20)
	ctx := t.Context()
	o, err := f.st.CreateOrder(ctx, f.facA, f.order(t, f.patA, f.visitA, t0, "CBC", "GLUCOSE"))
	if err != nil {
		t.Fatal(err)
	}
	if o.OrderNumber != "ORD-26-000001" || o.Status != "open" || o.Patient.FullName != "Salsabila" || o.Patient.MRN != "RM-1" || o.VisitID != f.visitA ||
		o.OrderedBy.FullName != "dr. Anindya" || !o.WaitForVisit || !o.OrderedAt.Equal(t0) || len(o.Items) != 2 || !o.FastingRequired() {
		t.Fatalf("order: %+v", o)
	}
	if o.Items[0].Accession != "LAB-26-000001" || o.Items[1].Accession != "LAB-26-000002" || o.Items[0].Status != "waiting_for_sample" || o.Items[0].TestName == "" {
		t.Errorf("items: %+v", o.Items)
	}
	next, err := f.st.CreateOrder(ctx, f.facA, f.order(t, f.patA, "", t0.Add(time.Hour), "CRP"))
	if err != nil || next.OrderNumber != "ORD-26-000002" || next.Items[0].Accession != "LAB-26-000003" || next.VisitID != "" {
		t.Fatalf("second: %+v %v", next, err)
	}
	other, err := f.st.CreateOrder(ctx, f.facB, domain.NewOrder{PatientID: f.patB, OrderedBy: f.doc, Priority: "urgent", Destination: "external",
		ExternalLabName: "Prodia", Tests: f.tests(t, f.facB, "CRP"), At: t0})
	if err != nil || other.OrderNumber != "ORD-26-000001" || other.Items[0].Status != "sent_external" {
		t.Fatalf("facility B numbering: %+v %v", other, err)
	}

	t.Run("isolation", func(t *testing.T) {
		if _, err := f.st.GetOrder(ctx, f.facB, o.ID); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("B reads A: %v", err)
		}
		if _, err := f.st.GetOrder(ctx, f.facA, "nope"); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("bad id: %v", err)
		}
		for name, in := range map[string]domain.NewOrder{
			"patient of B": f.order(t, f.patB, "", t0, "CBC"),
			"visit of B":   f.order(t, f.patA, f.visitB, t0, "CBC"),
		} {
			if _, err := f.st.CreateOrder(ctx, f.facA, in); !errors.Is(err, domain.ErrNotFound) {
				t.Errorf("%s: %v", name, err)
			}
		}
		if _, _, err := f.st.CancelOrder(ctx, f.facB, o.ID, f.doc, t0); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("B cancels A: %v", err)
		}
		// A failed insert rolls the counters back: no gap in the numbers.
		again, err := f.st.CreateOrder(ctx, f.facA, f.order(t, f.patA, "", t0, "CBC"))
		if err != nil || again.OrderNumber != "ORD-26-000003" || again.Items[0].Accession != "LAB-26-000004" {
			t.Errorf("numbers after failures: %+v %v", again, err)
		}
	})

	t.Run("list", func(t *testing.T) {
		rows, err := f.st.ListOrders(ctx, f.facA, domain.OrderFilter{Limit: 2})
		if err != nil || len(rows) != 3 {
			t.Fatalf("page: %v %v", rows, err)
		}
		for _, r := range rows {
			if len(r.Items) == 0 {
				t.Errorf("no items: %+v", r)
			}
		}
		rows, _ = f.st.ListOrders(ctx, f.facA, domain.OrderFilter{Limit: 10, VisitID: f.visitA})
		if len(rows) != 1 || rows[0].ID != o.ID {
			t.Errorf("visit filter: %v", rows)
		}
		// Day filters use the facility time zone (Asia/Jakarta by default): 03:12Z on 12-02 is 10:12 on 12-02.
		for from, want := range map[string]int{"2026-12-02": 3, "2026-12-03": 0} {
			if rows, _ := f.st.ListOrders(ctx, f.facA, domain.OrderFilter{Limit: 10, From: from}); len(rows) != want {
				t.Errorf("from %s: %d, want %d", from, len(rows), want)
			}
		}
		if rows, _ := f.st.ListOrders(ctx, f.facA, domain.OrderFilter{Limit: 10, To: "2026-12-01"}); len(rows) != 0 {
			t.Errorf("to filter: %v", rows)
		}
		if rows, _ := f.st.ListOrders(ctx, f.facA, domain.OrderFilter{Limit: 10, Destination: "external"}); len(rows) != 0 {
			t.Errorf("destination filter: %v", rows)
		}
		first, _ := f.st.ListOrders(ctx, f.facA, domain.OrderFilter{Limit: 1})
		rest, _ := f.st.ListOrders(ctx, f.facA, domain.OrderFilter{Limit: 10, Cursor: &domain.Cursor{At: first[0].OrderedAt, ID: first[0].ID}})
		if len(rest) != 2 || rest[0].ID == first[0].ID {
			t.Errorf("cursor: %v", rest)
		}
	})

	t.Run("counts and links", func(t *testing.T) {
		c, err := f.st.VisitCounts(ctx, f.facA, []string{f.visitA, f.visitB, "nope"})
		if err != nil || len(c) != 1 || c[f.visitA] != (domain.VisitCount{Pending: 1, Total: 1}) {
			t.Errorf("counts: %v %v", c, err)
		}
		if ids, _ := f.st.OrderIDsForVisit(ctx, f.facA, f.visitA); len(ids) != 1 || ids[0] != o.ID {
			t.Errorf("ids: %v", ids)
		}
		if n, _ := f.st.HeldOrders(ctx, f.facA, f.visitA); n != 1 {
			t.Errorf("held: %d", n)
		}
	})

	t.Run("cancel", func(t *testing.T) {
		got, changed, err := f.st.CancelOrder(ctx, f.facA, o.ID, f.doc, t0)
		if err != nil || !changed || got.Status != "cancelled" || got.WaitForVisit || got.Items[0].Status != "cancelled" {
			t.Fatalf("cancel: %+v %v %v", got, changed, err)
		}
		if _, changed, err := f.st.CancelOrder(ctx, f.facA, o.ID, f.doc, t0); err != nil || changed {
			t.Errorf("repeat: %v %v", changed, err)
		}
		if n, _ := f.st.HeldOrders(ctx, f.facA, f.visitA); n != 0 {
			t.Errorf("held after cancel: %d", n)
		}
		if c, _ := f.st.VisitCounts(ctx, f.facA, []string{f.visitA}); len(c) != 0 {
			t.Errorf("cancelled counted: %v", c)
		}
		if ids, _ := f.st.OrderIDsForVisit(ctx, f.facA, f.visitA); len(ids) != 0 {
			t.Errorf("cancelled linked: %v", ids)
		}
		// An order with a result is not cancellable.
		if _, err := f.pool.Exec(ctx, `UPDATE lab_results SET status = 'resulted' WHERE order_id = $1`, next.ID); err != nil {
			t.Fatal(err)
		}
		if _, _, err := f.st.CancelOrder(ctx, f.facA, next.ID, f.doc, t0); !errors.Is(err, domain.ErrOrderHasResults) {
			t.Errorf("with results: %v", err)
		}
	})

	t.Run("wait flag", func(t *testing.T) {
		if err := f.st.SetWaitForVisit(ctx, f.facA, next.ID, false); err != nil {
			t.Error(err)
		}
		if err := f.st.SetWaitForVisit(ctx, f.facB, next.ID, false); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("other facility: %v", err)
		}
	})
}

// TestParallelOrdersDoNotDeadlockASmallPool places orders concurrently on a pool of two connections. The order
// transaction takes the counter rows; anything that asked the pool for a second connection meanwhile would deadlock.
// Every order and accession number must also be unique.
func TestParallelOrdersDoNotDeadlockASmallPool(t *testing.T) {
	f := newFixture(t, 2)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	const n = 24
	var wg sync.WaitGroup
	orders := make([]domain.Order, n)
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			orders[i], errs[i] = f.st.CreateOrder(ctx, f.facA, f.order(t, f.patA, "", t0, "CBC", "CRP"))
		}()
	}
	wg.Wait()
	numbers, accessions := map[string]bool{}, map[string]bool{}
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("order %d: %v", i, errs[i])
		}
		numbers[orders[i].OrderNumber] = true
		for _, it := range orders[i].Items {
			accessions[it.Accession] = true
		}
	}
	if len(numbers) != n || len(accessions) != 2*n {
		t.Errorf("duplicates: %d numbers of %d, %d accessions of %d", len(numbers), n, len(accessions), 2*n)
	}
	if !numbers["ORD-26-000024"] || !accessions["LAB-26-000048"] {
		t.Errorf("numbers are not gapless: %v", numbers)
	}

	// Cancelling in parallel is safe too: exactly one call changes the order.
	changed := make([]bool, 8)
	for i := range changed {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, changed[i], _ = f.st.CancelOrder(ctx, f.facA, orders[0].ID, f.doc, t0)
		}()
	}
	wg.Wait()
	count := 0
	for _, c := range changed {
		if c {
			count++
		}
	}
	if count != 1 {
		t.Errorf("%d cancels changed the order", count)
	}
}
