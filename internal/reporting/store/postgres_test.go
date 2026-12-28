package store_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/platform/dbtest"
	"github.com/sangmul/medikmu-backend/internal/reporting/domain"
	"github.com/sangmul/medikmu-backend/internal/reporting/store"
)

type env struct {
	st         *store.Postgres
	pool       *pgxpool.Pool
	facA, facB string
	doctor     string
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
	e.facA = e.one(t, `INSERT INTO facilities (name, kind, timezone) VALUES ('A', 'clinic', 'Asia/Jakarta') RETURNING id::text`)
	e.facB = e.one(t, `INSERT INTO facilities (name, kind) VALUES ('B', 'clinic') RETURNING id::text`)
	e.doctor = e.one(t, `INSERT INTO users (email, full_name, password_hash) VALUES ('d@example.test', 'dr. Anindya', 'x') RETURNING id::text`)
	return e
}

func (e env) one(t *testing.T, q string, args ...any) string {
	t.Helper()
	var s string
	if err := e.pool.QueryRow(context.Background(), q, args...).Scan(&s); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return s
}

func (e env) exec(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := e.pool.Exec(context.Background(), q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

var seq int

func (e env) patient(t *testing.T, fac, name, nik, birth, payment, bpjs string) string {
	t.Helper()
	seq++
	var nikArg, bpjsArg any
	if nik != "" {
		nikArg = nik
	}
	if bpjs != "" {
		bpjsArg = bpjs
	}
	return e.one(t, `INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, nik, bpjs_number, consent_at)
		VALUES ($1, $2, $3, 'F', $4::date, '0812', $5, $6, $7, now()) RETURNING id::text`, fac, fmt.Sprintf("MRN-%d", seq), name, birth, payment, nikArg, bpjsArg)
}

var slot int

func (e env) visit(t *testing.T, fac, patient, startsAt, status string) string {
	t.Helper()
	slot++
	return e.one(t, `INSERT INTO appointments (facility_id, doctor_user_id, patient_id, starts_at, minutes, status, kind, source)
		VALUES ($1, $2, $3, $4::timestamptz + ($5 || ' minutes')::interval, 15, $6, 'inperson', 'staff') RETURNING id::text`, fac, e.doctor, patient, startsAt, fmt.Sprint(slot*20), status)
}

func TestReadiness(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.patient(t, e.facA, "Rendra", "3174010101200001", "2020-09-14", "private", "")
	e.patient(t, e.facA, "Siti Aminah", "", "1992-03-01", "private", "")
	e.patient(t, e.facA, "Budi", "12345", "1980-01-01", "bpjs", "") // an invalid NIK counts as missing
	e.patient(t, e.facA, "Bayi Kecil", "", "2026-06-01", "private", "")
	e.patient(t, e.facA, "Bayi Tepat Setahun", "", "2025-11-30", "private", "")
	e.patient(t, e.facA, "Sudah Satu Tahun", "", "2025-11-29", "private", "")
	archived := e.patient(t, e.facA, "Diarsipkan", "", "1970-01-01", "private", "")
	e.exec(t, `UPDATE patients SET archived_at = now() WHERE id = $1`, archived)
	e.patient(t, e.facB, "Orang Lain", "", "1970-01-01", "private", "")
	today := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)
	r, err := e.st.Readiness(ctx, e.facA, today, 2, "")
	if err != nil {
		t.Fatal(err)
	}
	if r.Total != 6 || r.WithNIK != 1 || r.BabiesWithoutNIK != 2 || r.MissingCount != 3 {
		t.Fatalf("counts: %+v", r)
	}
	if len(r.Missing) != 2 || r.Missing[0].Name != "Budi" || r.Missing[1].Name != "Siti Aminah" || r.Missing[1].AgeYears != 34 || r.Next == "" {
		t.Fatalf("page 1: %+v", r)
	}
	r2, err := e.st.Readiness(ctx, e.facA, today, 2, r.Next)
	if err != nil || len(r2.Missing) != 1 || r2.Missing[0].Name != "Sudah Satu Tahun" || r2.Next != "" {
		t.Fatalf("page 2: %+v %v", r2, err)
	}
	if _, err := e.st.Readiness(ctx, e.facA, today, 2, "junk"); !errors.Is(err, domain.ErrBadCursor) {
		t.Fatalf("bad cursor: %v", err)
	}
	other, _ := e.st.Readiness(ctx, e.facB, today, 50, "")
	if other.Total != 1 || other.MissingCount != 1 || other.Missing[0].Name != "Orang Lain" {
		t.Fatalf("facility B: %+v", other)
	}
}

func TestFHIRData(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	withNIK := e.patient(t, e.facA, "Rendra", "3174010101200001", "2020-09-14", "private", "")
	noNIK := e.patient(t, e.facA, "Tanpa NIK", "", "1990-01-01", "private", "")
	foreign := e.patient(t, e.facB, "Asing", "3174010101200002", "1990-01-01", "private", "")
	v1 := e.visit(t, e.facA, withNIK, "2026-11-29T02:00:00Z", "done")
	v2 := e.visit(t, e.facA, withNIK, "2026-11-28T02:00:00Z", "done")
	e.visit(t, e.facA, withNIK, "2026-11-27T02:00:00Z", "booked") // not finished
	e.visit(t, e.facA, withNIK, "2026-12-30T02:00:00Z", "done")   // outside the range
	e.visit(t, e.facA, noNIK, "2026-11-29T03:00:00Z", "done")     // skipped
	e.visit(t, e.facA, noNIK, "2026-11-29T04:00:00Z", "done")     // same skipped patient
	e.visit(t, e.facB, foreign, "2026-11-29T02:00:00Z", "done")   // another facility
	e.exec(t, `INSERT INTO diagnoses (facility_id, patient_id, appointment_id, code, title, kind, since) VALUES ($1, $2, $3, 'J06.9', 'URTI', 'primary', '2026-11-29')`, e.facA, withNIK, v1)
	e.exec(t, `INSERT INTO diagnoses (facility_id, patient_id, appointment_id, code, title, kind, since) VALUES ($1, $2, $3, NULL, 'Uncoded', 'secondary', '2026-11-29')`, e.facA, withNIK, v1)
	e.exec(t, `INSERT INTO diagnoses (facility_id, patient_id, appointment_id, code, title, kind, since, removed_at) VALUES ($1, $2, $3, 'A09', 'Removed', 'secondary', '2026-11-29', now())`, e.facA, withNIK, v1)
	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	d, err := e.st.FHIR(ctx, e.facA, from, to)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Patients) != 1 || d.Patients[0].NIK != "3174010101200001" || d.Patients[0].BirthDate != "2020-09-14" || d.SkippedPatients != 1 {
		t.Fatalf("patients: %+v skipped %d", d.Patients, d.SkippedPatients)
	}
	if len(d.Visits) != 2 || d.Visits[0].ID != v2 || d.Visits[1].ID != v1 {
		t.Fatalf("visits in time order: %+v", d.Visits)
	}
	if len(d.Visits[0].Diagnoses) != 0 || len(d.Visits[1].Diagnoses) != 1 || d.Visits[1].Diagnoses[0].Code != "J06.9" {
		t.Fatalf("only the coded, not removed diagnosis of its own visit: %+v", d.Visits)
	}
	if b, _ := e.st.FHIR(ctx, e.facB, from, to); len(b.Visits) != 1 || b.Patients[0].Name != "Asing" {
		t.Fatalf("facility B: %+v", b)
	}
}

func TestVisitReportPayers(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	bpjsType := e.patient(t, e.facA, "A", "", "1990-01-01", "bpjs", "")
	bpjsNumber := e.patient(t, e.facA, "B", "", "1990-01-01", "private", "0001234567890")
	private := e.patient(t, e.facA, "C", "", "1990-01-01", "insurance", "")
	e.visit(t, e.facA, bpjsType, "2026-11-10T02:00:00Z", "done")
	e.visit(t, e.facA, bpjsNumber, "2026-11-11T02:00:00Z", "done")
	e.visit(t, e.facA, private, "2026-11-12T02:00:00Z", "done")
	e.visit(t, e.facA, private, "2026-11-13T02:00:00Z", "cancelled")
	e.visit(t, e.facA, private, "2026-12-01T02:00:00Z", "done")
	rows, err := e.st.Visits(ctx, e.facA, time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	if err != nil || len(rows) != 2 || rows[0].Payer != "BPJS" || rows[0].Visits != 2 || rows[1].Payer != "Private" || rows[1].Visits != 1 || rows[0].Doctor != "dr. Anindya" {
		t.Fatalf("rows: %+v %v", rows, err)
	}
	if other, _ := e.st.Visits(ctx, e.facB, time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)); len(other) != 0 {
		t.Fatal("facility B sees facility A's visits")
	}
}

func TestEvidenceCounts(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	p := e.patient(t, e.facA, "Rendra", "3174010101200001", "2020-09-14", "private", "")
	e.patient(t, e.facA, "Tanpa", "", "1990-01-01", "private", "")
	e.exec(t, `INSERT INTO pregnancies (facility_id, patient_id, lmp, gravida, para, created_by) VALUES ($1, $2, '2026-08-01', 1, 0, $3)`, e.facA, p, e.doctor)
	e.exec(t, `INSERT INTO immunization_doses (facility_id, patient_id, code, given_on, batch_no, expiry, site, vaccinator, consent_id, created_by)
		VALUES ($1, $2, 'bcg', '2026-09-01', 'B1', '2027-01-01', 'Left upper arm', 'Ns. Dewi', gen_random_uuid(), $3)`, e.facA, p, e.doctor)
	e.exec(t, `INSERT INTO immunization_doses (facility_id, patient_id, code, given_on, batch_no, expiry, site, vaccinator, consent_id, created_by, void_at, void_by, void_reason)
		VALUES ($1, $2, 'polio', '2026-09-01', 'B1', '2027-01-01', 'Oral', 'Ns. Dewi', gen_random_uuid(), $3, now(), $3, 'mistake')`, e.facA, p, e.doctor)
	e.exec(t, `INSERT INTO incidents (facility_id, number, incident_date, reported_by, type, category, grade, location, description, immediate_action, due_date)
		VALUES ($1, 'INS-2026-0001', '2026-11-01', $2, 'KNC', 'Other', 'blue', 'Room', 'Something happened', 'None', '2026-11-08')`, e.facA, e.doctor)
	got, err := e.st.Evidence(ctx, e.facA)
	if err != nil {
		t.Fatal(err)
	}
	want := domain.Evidence{VaccineDoses: 1, PregnancyRecords: 1, Incidents: 1, OpenIncidents: 1, PatientsWithNIK: 1, Patients: 2}
	if got != want {
		t.Fatalf("evidence: %+v want %+v", got, want)
	}
	if other, _ := e.st.Evidence(ctx, e.facB); other != (domain.Evidence{}) {
		t.Fatalf("facility B: %+v", other)
	}
}

func TestFHIRImmunizationsData(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	withNIK := e.patient(t, e.facA, "Rendra", "3174010101200001", "2026-01-14", "private", "")
	noNIK := e.patient(t, e.facA, "Tanpa NIK", "", "2026-02-01", "private", "")
	foreign := e.patient(t, e.facB, "Asing", "3174010101200002", "2026-01-01", "private", "")
	dose := func(fac, patient, code, custom, given string, void bool) string {
		id := e.one(t, `INSERT INTO immunization_doses (facility_id, patient_id, code, custom_name, given_on, batch_no, expiry, site, vaccinator, consent_id, created_by)
			VALUES ($1, $2, $3, NULLIF($4, ''), $5::date, 'B1', '2027-12-31', 'Left thigh', 'Bidan Sari', gen_random_uuid(), $6) RETURNING id::text`, fac, patient, code, custom, given, e.doctor)
		if void {
			e.exec(t, `UPDATE immunization_doses SET void_at = now(), void_by = $2, void_reason = 'wrong vial' WHERE id = $1`, id, e.doctor)
		}
		return id
	}
	d1 := dose(e.facA, withNIK, "dpt1", "", "2026-11-10", false)
	d2 := dose(e.facA, withNIK, "custom", "Rabies", "2026-11-30", false) // last day is included
	dose(e.facA, withNIK, "pcv1", "", "2026-11-11", true)                // voided
	dose(e.facA, withNIK, "bcg", "", "2026-10-31", false)                // before the range
	dose(e.facA, withNIK, "hb0", "", "2026-12-01", false)                // after the range
	dose(e.facA, noNIK, "dpt1", "", "2026-11-10", false)                 // skipped
	dose(e.facA, noNIK, "pcv1", "", "2026-11-12", false)                 // same skipped patient
	dose(e.facB, foreign, "dpt1", "", "2026-11-10", false)               // another facility
	d, err := e.st.FHIRImmunizations(ctx, e.facA, "2026-11-01", "2026-11-30")
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Patients) != 1 || d.Patients[0].NIK != "3174010101200001" || d.SkippedPatients != 1 {
		t.Fatalf("patients: %+v skipped %d", d.Patients, d.SkippedPatients)
	}
	if len(d.Doses) != 2 || d.Doses[0].ID != d1 || d.Doses[1].ID != d2 || d.Doses[1].Custom != "Rabies" || d.Doses[0].Expiry != "2027-12-31" || d.Doses[0].Site != "Left thigh" {
		t.Fatalf("doses in date order, not voided, in range: %+v", d.Doses)
	}
	if b, _ := e.st.FHIRImmunizations(ctx, e.facB, "2026-11-01", "2026-11-30"); len(b.Doses) != 1 || b.Patients[0].Name != "Asing" || b.SkippedPatients != 0 {
		t.Fatalf("facility B: %+v", b)
	}
	if none, err := e.st.FHIRImmunizations(ctx, e.facA, "2025-01-01", "2025-01-31"); err != nil || len(none.Doses) != 0 || len(none.Patients) != 0 {
		t.Fatalf("empty range: %+v %v", none, err)
	}
}
