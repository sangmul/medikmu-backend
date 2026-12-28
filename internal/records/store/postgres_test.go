package store_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/platform/dbtest"
	"github.com/sangmul/medikmu-backend/internal/records/domain"
	"github.com/sangmul/medikmu-backend/internal/records/store"
)

// fixture is two facilities with a nurse, a doctor, one patient and a few visits each.
type fixture struct {
	st               *store.Postgres
	pool             *pgxpool.Pool
	facA, facB       string
	nurse, doc       string
	patA, patB       string
	visit1, visit2   string // facility A, patient A
	visitB           string // facility B, patient B
	visitNoPatientA  string
	visitOtherPatien string // facility A, a second patient
	patA2            string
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
	one(&f.nurse, `INSERT INTO users (email, password_hash, full_name) VALUES ('dewi@a.test', 'x', 'Nurse Dewi') RETURNING id::text`)
	one(&f.doc, `INSERT INTO users (email, password_hash, full_name) VALUES ('dok@a.test', 'x', 'dr. Anindya') RETURNING id::text`)
	patient := func(dst *string, fac, mrn, name string) {
		one(dst, `INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, consent_at)
			VALUES ($1, $2, $3, 'F', '2024-07-14', '0812', 'private', now()) RETURNING id::text`, fac, mrn, name)
	}
	patient(&f.patA, f.facA, "RM-1", "Salsabila")
	patient(&f.patA2, f.facA, "RM-2", "Kenzo")
	patient(&f.patB, f.facB, "RM-1", "Bob")
	base := time.Date(2026, 12, 1, 2, 0, 0, 0, time.UTC) // 09:00 WIB
	visit := func(dst *string, fac, pat string, hours int) {
		var p any
		if pat != "" {
			p = pat
		}
		one(dst, `INSERT INTO appointments (facility_id, doctor_user_id, patient_id, requested_patient, starts_at, minutes, status)
			VALUES ($1, $2, $3, CASE WHEN $3::uuid IS NULL THEN '{"full_name":"x","birth_date":"2024-01-01","sex":"F"}'::jsonb END, $4, 30, 'in_room')
			RETURNING id::text`, fac, f.doc, p, base.Add(time.Duration(hours)*time.Hour))
	}
	visit(&f.visit1, f.facA, f.patA, 0)
	visit(&f.visit2, f.facA, f.patA, 1)
	visit(&f.visitNoPatientA, f.facA, "", 2)
	visit(&f.visitOtherPatien, f.facA, f.patA2, 3)
	visit(&f.visitB, f.facB, f.patB, 0)
	return f
}

func fp(x float64) *float64 { return &x }
func ip(x int) *int         { return &x }

func TestVitalsSaveReplaceAndHistory(t *testing.T) {
	f := newFixture(t, 20)
	ctx := context.Background()
	at := time.Date(2026, 12, 1, 2, 55, 0, 0, time.UTC)

	v, created, err := f.st.SaveVitals(ctx, f.facA, f.visit1, f.patA, f.nurse, domain.Vitals{WeightKg: 11.8, HeightCm: fp(86), TempC: fp(36.8), HRBpm: ip(112), SpO2Pct: ip(98), BPSys: ip(98), BPDia: ip(62)}, at)
	if err != nil || !created {
		t.Fatalf("first save: %v created=%v", err, created)
	}
	want := domain.Vitals{VisitID: f.visit1, PatientID: f.patA, Date: "2026-12-01", WeightKg: 11.8, HeightCm: fp(86), TempC: fp(36.8), HRBpm: ip(112), SpO2Pct: ip(98),
		BPSys: ip(98), BPDia: ip(62), MeasuredAt: at, MeasuredBy: domain.Person{ID: f.nurse, FullName: "Nurse Dewi"}}
	if !reflect.DeepEqual(v, want) {
		t.Fatalf("saved:\n got %+v\nwant %+v", v, want)
	}

	// Replacing keeps the old set in the history and the new set becomes current; unset fields become NULL again.
	later := at.Add(30 * time.Minute)
	v, created, err = f.st.SaveVitals(ctx, f.facA, f.visit1, f.patA, f.doc, domain.Vitals{WeightKg: 12}, later)
	if err != nil || created {
		t.Fatalf("replace: %v created=%v", err, created)
	}
	if v.WeightKg != 12 || v.HeightCm != nil || v.BPSys != nil || v.MeasuredBy.FullName != "dr. Anindya" || !v.MeasuredAt.Equal(later) {
		t.Fatalf("replaced: %+v", v)
	}
	var n int
	var oldWeight float64
	var replacedBy string
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*), max(weight_kg)::float8, max(replaced_by::text) FROM visit_vitals_history WHERE appointment_id = $1`, f.visit1).Scan(&n, &oldWeight, &replacedBy); err != nil {
		t.Fatal(err)
	}
	if n != 1 || oldWeight != 11.8 || replacedBy != f.doc {
		t.Fatalf("history: n=%d weight=%v replaced_by=%s", n, oldWeight, replacedBy)
	}
	var cnt int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM visit_vitals WHERE appointment_id = $1`, f.visit1).Scan(&cnt); err != nil || cnt != 1 {
		t.Fatalf("one current row per visit: %d %v", cnt, err)
	}

	// The history is append-only, enforced by the database.
	if _, err := f.pool.Exec(ctx, `UPDATE visit_vitals_history SET weight_kg = 1`); err == nil {
		t.Error("history UPDATE must be rejected")
	}
	if _, err := f.pool.Exec(ctx, `DELETE FROM visit_vitals_history`); err == nil {
		t.Error("history DELETE must be rejected")
	}
}

func TestVitalsDatabaseConstraints(t *testing.T) {
	f := newFixture(t, 20)
	ctx := context.Background()
	for name, q := range map[string]string{
		"weight 0":         `weight_kg = 0`,
		"weight 251":       `weight_kg = 251`,
		"bp needs both":    `bp_sys = 120, bp_dia = NULL`,
		"sys over dia":     `bp_sys = 80, bp_dia = 90`,
		"spo2 over 100":    `spo2_pct = 101`,
		"temp 43.5":        `temp_c = 43.5`,
		"hr 29":            `hr_bpm = 29`,
		"height 29":        `height_cm = 29`,
		"diastolic 161":    `bp_sys = 200, bp_dia = 161`,
		"systolic 261":     `bp_sys = 261, bp_dia = 100`,
		"spo2 under range": `spo2_pct = 49`,
	} {
		if _, _, err := f.st.SaveVitals(ctx, f.facA, f.visit1, f.patA, f.nurse, domain.Vitals{WeightKg: 10}, time.Now()); err != nil {
			t.Fatal(err)
		}
		if _, err := f.pool.Exec(ctx, `UPDATE visit_vitals SET `+q+` WHERE appointment_id = $1`, f.visit1); err == nil {
			t.Errorf("%s: the database accepted it", name)
		}
	}
}

func TestVitalsFacilityIsolation(t *testing.T) {
	f := newFixture(t, 20)
	ctx := context.Background()
	if _, _, err := f.st.SaveVitals(ctx, f.facA, f.visit1, f.patA, f.nurse, domain.Vitals{WeightKg: 11.8}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.st.SaveVitals(ctx, f.facB, f.visitB, f.patB, f.nurse, domain.Vitals{WeightKg: 70}, time.Now()); err != nil {
		t.Fatal(err)
	}
	// Facility B cannot read, list, replace or insert against facility A's visit or patient.
	if _, err := f.st.VisitVitals(ctx, f.facB, f.visit1); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("read A's visit as B: %v", err)
	}
	if rows, err := f.st.PatientVitals(ctx, f.facB, f.patA, domain.VitalsFilter{Limit: 10}); err != nil || len(rows) != 0 {
		t.Errorf("list A's patient as B: %v %v", rows, err)
	}
	if m, err := f.st.VitalsForVisits(ctx, f.facB, []string{f.visit1, f.visitB, "not-a-uuid"}); err != nil || len(m) != 1 || m[f.visitB].WeightKg != 70 {
		t.Errorf("batch as B: %v %v", m, err)
	}
	if _, _, err := f.st.SaveVitals(ctx, f.facB, f.visit1, f.patA, f.nurse, domain.Vitals{WeightKg: 1}, time.Now()); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("replace A's set as B: %v", err)
	}
	if v, _ := f.st.VisitVitals(ctx, f.facA, f.visit1); v.WeightKg != 11.8 {
		t.Errorf("A's set was changed by B: %v", v.WeightKg)
	}
	// A visit that does not belong to the facility or the patient cannot get vitals even with a wrong id pairing.
	if _, _, err := f.st.SaveVitals(ctx, f.facA, f.visit2, f.patA2, f.nurse, domain.Vitals{WeightKg: 1}, time.Now()); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("another patient's visit: %v", err)
	}
	if _, _, err := f.st.SaveVitals(ctx, f.facA, f.visitB, f.patB, f.nurse, domain.Vitals{WeightKg: 1}, time.Now()); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("B's visit as A: %v", err)
	}
}

func TestPatientVitalsPagingAndDates(t *testing.T) {
	f := newFixture(t, 20)
	ctx := context.Background()
	// visit1 (09:00 WIB 2026-12-01) measured later than visit2, so it sorts first.
	base := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	for i, v := range []string{f.visit2, f.visit1} {
		if _, _, err := f.st.SaveVitals(ctx, f.facA, v, f.patA, f.nurse, domain.Vitals{WeightKg: float64(10 + i)}, base.Add(time.Duration(i)*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := f.st.PatientVitals(ctx, f.facA, f.patA, domain.VitalsFilter{Limit: 1})
	if err != nil || len(rows) != 2 || rows[0].VisitID != f.visit1 {
		t.Fatalf("page 1 (limit+1 rows): %+v %v", rows, err)
	}
	rows, err = f.st.PatientVitals(ctx, f.facA, f.patA, domain.VitalsFilter{Limit: 1, Cursor: &domain.Cursor{At: rows[0].MeasuredAt, ID: rows[0].VisitID}})
	if err != nil || len(rows) != 1 || rows[0].VisitID != f.visit2 {
		t.Fatalf("page 2: %+v %v", rows, err)
	}
	for q, want := range map[string]int{"2026-12-01|2026-12-01": 2, "2026-12-02|": 0, "|2026-11-30": 0, "2026-12-01|": 2} {
		var from, to string
		for i, c := range q {
			if c == '|' {
				from, to = q[:i], q[i+1:]
			}
		}
		rows, err := f.st.PatientVitals(ctx, f.facA, f.patA, domain.VitalsFilter{From: from, To: to, Limit: 10})
		if err != nil || len(rows) != want {
			t.Errorf("range %q: %d rows %v, want %d", q, len(rows), err, want)
		}
	}
	// 2026-12-01 23:30 UTC is already 2026-12-02 in Jakarta.
	if _, err := f.pool.Exec(ctx, `UPDATE appointments SET starts_at = '2026-12-01 23:30+00' WHERE id = $1`, f.visit2); err != nil {
		t.Fatal(err)
	}
	v, err := f.st.VisitVitals(ctx, f.facA, f.visit2)
	if err != nil || v.Date != "2026-12-02" {
		t.Fatalf("local date: %v %v", v.Date, err)
	}
}

// A transaction holds one connection. With a 2-connection pool and many concurrent saves, a store that asked the pool
// for a second connection while inside its transaction would deadlock; this test finishes only if it does not.
func TestParallelVitalSavesOnSmallPool(t *testing.T) {
	f := newFixture(t, 2)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	const n = 24
	var wg sync.WaitGroup
	created := make([]bool, n)
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, created[i], errs[i] = f.st.SaveVitals(ctx, f.facA, f.visit1, f.patA, f.nurse, domain.Vitals{WeightKg: float64(10 + i)}, time.Now())
		}()
	}
	wg.Wait()
	firsts := 0
	for i := range errs {
		if errs[i] != nil {
			t.Fatalf("save %d: %v", i, errs[i])
		}
		if created[i] {
			firsts++
		}
	}
	if firsts != 1 {
		t.Fatalf("exactly one save is the first, got %d", firsts)
	}
	var hist, cur int
	if err := f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM visit_vitals_history WHERE appointment_id = $1), (SELECT count(*) FROM visit_vitals WHERE appointment_id = $1)`, f.visit1).Scan(&hist, &cur); err != nil {
		t.Fatal(err)
	}
	if cur != 1 || hist != n-1 {
		t.Fatalf("one current set and %d replaced ones, got current=%d history=%d", n-1, cur, hist)
	}
}

func dx(f *fixture, visit, code, kind, status string) domain.Diagnosis {
	return domain.Diagnosis{PatientID: f.patA, VisitID: visit, Code: code, Title: "Title " + code, Kind: kind, Status: status, Note: "note", Since: "2026-12-01",
		AddedBy: domain.Person{ID: f.doc}}
}

func TestDiagnosesLifecycle(t *testing.T) {
	f := newFixture(t, 20)
	ctx := context.Background()
	d, err := f.st.CreateDiagnosis(ctx, f.facA, dx(f, f.visit1, "J06.9", "primary", "active"))
	if err != nil {
		t.Fatal(err)
	}
	if d.ID == "" || d.Code != "J06.9" || d.VisitID != f.visit1 || d.Since != "2026-12-01" || d.ResolvedOn != "" || d.AddedBy.FullName != "dr. Anindya" || d.CreatedAt.IsZero() || d.RemovedAt != nil {
		t.Fatalf("created: %+v", d)
	}
	nocode, err := f.st.CreateDiagnosis(ctx, f.facA, domain.Diagnosis{PatientID: f.patA, Title: "Working", Kind: "secondary", Status: "workup", Since: "2026-12-01", AddedBy: domain.Person{ID: f.doc}})
	if err != nil || nocode.Code != "" || nocode.VisitID != "" {
		t.Fatalf("working diagnosis: %+v %v", nocode, err)
	}

	// One primary per visit, also while a second insert races (unique partial index).
	if _, err := f.st.CreateDiagnosis(ctx, f.facA, dx(f, f.visit1, "I10", "primary", "active")); !errors.Is(err, domain.ErrPrimaryExists) {
		t.Fatalf("second primary: %v", err)
	}
	if _, err := f.st.CreateDiagnosis(ctx, f.facA, dx(f, f.visit2, "I10", "primary", "active")); err != nil {
		t.Fatalf("primary on another visit: %v", err)
	}
	sec, err := f.st.CreateDiagnosis(ctx, f.facA, dx(f, f.visit1, "I10", "secondary", "active"))
	if err != nil {
		t.Fatal(err)
	}
	sec.Kind = "primary"
	if _, err := f.st.SaveDiagnosis(ctx, f.facA, sec); !errors.Is(err, domain.ErrPrimaryExists) {
		t.Fatalf("promote: %v", err)
	}

	// Save.
	d.Status, d.ResolvedOn, d.Note, d.Code = "resolved", "2026-12-05", "done", ""
	saved, err := f.st.SaveDiagnosis(ctx, f.facA, d)
	if err != nil || saved.Status != "resolved" || saved.ResolvedOn != "2026-12-05" || saved.Note != "done" || saved.Code != "" || saved.Title != d.Title {
		t.Fatalf("save: %+v %v", saved, err)
	}

	// Soft remove: hidden from get/list/save/remove, still there with include_removed, and frees the primary slot.
	at := time.Date(2026, 12, 2, 1, 0, 0, 0, time.UTC)
	removed, err := f.st.RemoveDiagnosis(ctx, f.facA, d.ID, f.doc, "entered by mistake", at)
	if err != nil || removed.RemovedAt == nil || !removed.RemovedAt.Equal(at) || removed.RemovedReason != "entered by mistake" {
		t.Fatalf("remove: %+v %v", removed, err)
	}
	if _, err := f.st.GetDiagnosis(ctx, f.facA, d.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("get removed: %v", err)
	}
	if _, err := f.st.SaveDiagnosis(ctx, f.facA, d); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("save removed: %v", err)
	}
	if _, err := f.st.RemoveDiagnosis(ctx, f.facA, d.ID, f.doc, "", at); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("remove twice: %v", err)
	}
	var kept int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM diagnoses WHERE id = $1 AND removed_at IS NOT NULL AND removed_by = $2`, d.ID, f.doc).Scan(&kept); err != nil || kept != 1 {
		t.Errorf("a removed diagnosis stays in the table: %d %v", kept, err)
	}
	rows, err := f.st.ListDiagnoses(ctx, f.facA, f.patA, domain.DiagnosisFilter{Limit: 10})
	if err != nil || len(rows) != 3 {
		t.Fatalf("list hides removed: %d %v", len(rows), err)
	}
	for _, r := range rows {
		if r.ID == d.ID {
			t.Errorf("removed entry listed")
		}
	}
	rows, _ = f.st.ListDiagnoses(ctx, f.facA, f.patA, domain.DiagnosisFilter{Limit: 10, IncludeRemoved: true})
	if len(rows) != 4 {
		t.Errorf("include_removed: %d", len(rows))
	}
	if _, err := f.st.CreateDiagnosis(ctx, f.facA, dx(f, f.visit1, "J00", "primary", "active")); err != nil {
		t.Errorf("a removed primary frees the slot: %v", err)
	}
}

func TestDiagnosesIsolationAndFilters(t *testing.T) {
	f := newFixture(t, 20)
	ctx := context.Background()
	a, err := f.st.CreateDiagnosis(ctx, f.facA, dx(f, f.visit1, "J06.9", "primary", "active"))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := f.st.CreateDiagnosis(ctx, f.facA, dx(f, "", "I10", "secondary", "workup"))
	c, _ := f.st.CreateDiagnosis(ctx, f.facA, dx(f, f.visit2, "R05", "secondary", "resolved"))

	// Facility B: nothing visible or changeable; inserts must be inside the facility.
	if _, err := f.st.GetDiagnosis(ctx, f.facB, a.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("get: %v", err)
	}
	if rows, _ := f.st.ListDiagnoses(ctx, f.facB, f.patA, domain.DiagnosisFilter{Limit: 10, IncludeRemoved: true}); len(rows) != 0 {
		t.Errorf("list: %v", rows)
	}
	a.Note = "hacked"
	if _, err := f.st.SaveDiagnosis(ctx, f.facB, a); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("save: %v", err)
	}
	if _, err := f.st.RemoveDiagnosis(ctx, f.facB, a.ID, f.doc, "", time.Now()); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("remove: %v", err)
	}
	if _, err := f.st.CreateDiagnosis(ctx, f.facB, dx(f, "", "J06.9", "secondary", "active")); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("create for A's patient as B: %v", err)
	}
	if _, err := f.st.CreateDiagnosis(ctx, f.facA, dx(f, f.visitB, "J06.9", "secondary", "active")); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("create on B's visit as A: %v", err)
	}
	other := dx(f, f.visitOtherPatien, "J06.9", "secondary", "active")
	if _, err := f.st.CreateDiagnosis(ctx, f.facA, other); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("another patient's visit: %v", err)
	}
	if got, _ := f.st.GetDiagnosis(ctx, f.facA, a.ID); got.Note != "note" {
		t.Errorf("A's diagnosis changed: %q", got.Note)
	}

	ids := func(rows []domain.Diagnosis) []string {
		var out []string
		for _, r := range rows {
			out = append(out, r.ID)
		}
		return out
	}
	list := func(flt domain.DiagnosisFilter) []string {
		flt.Limit = 10
		rows, err := f.st.ListDiagnoses(ctx, f.facA, f.patA, flt)
		if err != nil {
			t.Fatal(err)
		}
		return ids(rows)
	}
	if got := list(domain.DiagnosisFilter{}); !reflect.DeepEqual(got, []string{c.ID, b.ID, a.ID}) {
		t.Errorf("order: %v", got)
	}
	if got := list(domain.DiagnosisFilter{Statuses: []string{"workup", "resolved"}}); !reflect.DeepEqual(got, []string{c.ID, b.ID}) {
		t.Errorf("status: %v", got)
	}
	if got := list(domain.DiagnosisFilter{VisitID: f.visit1}); !reflect.DeepEqual(got, []string{a.ID}) {
		t.Errorf("visit: %v", got)
	}
	if got := list(domain.DiagnosisFilter{Cursor: &domain.Cursor{At: c.CreatedAt, ID: c.ID}}); !reflect.DeepEqual(got, []string{b.ID, a.ID}) {
		t.Errorf("cursor: %v", got)
	}
	if rows, _ := f.st.ListDiagnoses(ctx, f.facA, f.patA, domain.DiagnosisFilter{Limit: 2}); len(rows) != 3 {
		t.Errorf("limit+1 rows: %d", len(rows))
	}
}

// Two doctors adding a primary diagnosis to the same visit at once: one wins, the other gets primary_exists.
func TestParallelPrimaryDiagnosesOnSmallPool(t *testing.T) {
	f := newFixture(t, 2)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	const n = 12
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = f.st.CreateDiagnosis(ctx, f.facA, dx(f, f.visit1, "J06.9", "primary", "active"))
		}()
	}
	wg.Wait()
	won, lost := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			won++
		case errors.Is(err, domain.ErrPrimaryExists):
			lost++
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if won != 1 || lost != n-1 {
		t.Fatalf("won=%d lost=%d", won, lost)
	}
}

func TestIcd10Catalog(t *testing.T) {
	f := newFixture(t, 20)
	ctx := context.Background()

	var total int
	var groups int
	if err := f.pool.QueryRow(ctx, `SELECT count(*), count(DISTINCT group_name) FROM icd10_codes`).Scan(&total, &groups); err != nil {
		t.Fatal(err)
	}
	if total < 150 || groups < 15 {
		t.Fatalf("seed too small: %d codes in %d chapters", total, groups)
	}
	// Every code of the web app's sample catalog that the issue names as the seed minimum.
	for _, code := range []string{"A01.0", "A90", "B05.9", "D50.9", "E11.9", "F32.1", "G43.9", "H66.9", "I10", "J06.9", "J45.9", "K29.7", "L20.9", "M54.5", "N39.0", "O80", "R50.9", "S93.4", "T78.4", "Z27.4"} {
		e, err := f.st.GetIcd10(ctx, code)
		if err != nil || e.Name == "" || e.NameID == "" || e.Group == "" {
			t.Errorf("seed misses %s: %+v %v", code, e, err)
		}
	}
	if _, err := f.st.GetIcd10(ctx, "Z99.9"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("unknown: %v", err)
	}

	// The SQL ranking must agree with the in-memory ranking (the port of the web logic) on the whole seed.
	rows, err := f.pool.Query(ctx, `SELECT code, name_en, name_id, group_name FROM icd10_codes`)
	if err != nil {
		t.Fatal(err)
	}
	var all []domain.Icd10
	for rows.Next() {
		var e domain.Icd10
		if err := rows.Scan(&e.Code, &e.Name, &e.NameID, &e.Group); err != nil {
			t.Fatal(err)
		}
		all = append(all, e)
	}
	rows.Close()
	queries := []string{"j06", "J06.9", "j 069", "j069", "acute", "infection upper", "hypertens", "i1", "diabetes type 2", "pain", "fever", "demam", "infeksi saluran", "radang", "100%", "a_b", "..", " tb", "e11", "z", "Batuk"}
	for _, lang := range []string{"en", "id"} {
		for _, q := range queries {
			for _, limit := range []int{3, 50} {
				got, err := f.st.SearchIcd10(ctx, q, lang, limit)
				if err != nil {
					t.Fatalf("%q: %v", q, err)
				}
				want := domain.RankIcd10(all, q, lang, limit)
				if len(got) == 0 && len(want) == 0 {
					continue
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("lang=%s q=%q limit=%d:\n sql  %v\n port %v", lang, q, limit, codesOf(got), codesOf(want))
				}
			}
		}
	}
	// Spot checks of the documented ranking.
	got, _ := f.st.SearchIcd10(ctx, "J06.9", "en", 8)
	if len(got) == 0 || got[0].Code != "J06.9" || got[0].NameID == "" || got[0].Group != "Diseases of the respiratory system" {
		t.Errorf("exact code first: %v", got)
	}
	got, _ = f.st.SearchIcd10(ctx, "j06", "en", 8)
	if !reflect.DeepEqual(codesOf(got), []string{"J06.0", "J06.9"}) {
		t.Errorf("code prefix, ties by code: %v", codesOf(got))
	}
	if got, err := f.st.SearchIcd10(ctx, "  ", "en", 8); err != nil || len(got) != 0 {
		t.Errorf("blank: %v %v", got, err)
	}
	if got, _ := f.st.SearchIcd10(ctx, "100%", "en", 8); len(got) != 0 {
		t.Errorf("LIKE wildcards must be literal: %v", got)
	}
}

func codesOf(es []domain.Icd10) []string {
	out := make([]string, len(es))
	for i, e := range es {
		out[i] = e.Code
	}
	return out
}
