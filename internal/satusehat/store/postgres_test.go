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
	"github.com/sangmul/medikmu-backend/internal/satusehat/domain"
	"github.com/sangmul/medikmu-backend/internal/satusehat/store"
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
	unlock := dbtest.Lock(ctx, t, url)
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

func (e env) patient(t *testing.T, fac, nik string) string {
	t.Helper()
	seq++
	var nikArg any
	if nik != "" {
		nikArg = nik
	}
	return e.one(t, `INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, nik, consent_at)
		VALUES ($1, $2, 'Pasien Uji', 'F', '2020-01-01', '0812', 'private', $3, now()) RETURNING id::text`, fac, fmt.Sprintf("MRN-%d", seq), nikArg)
}

// visit inserts an appointment that finished at the given time.
func (e env) visit(t *testing.T, fac, patient, status string, completed time.Time) string {
	t.Helper()
	seq++
	return e.one(t, `INSERT INTO appointments (facility_id, doctor_user_id, patient_id, starts_at, minutes, status, kind, source, completed_at)
		VALUES ($1, $2, $3, $4::timestamptz - interval '30 minutes' + ($5 || ' minutes')::interval, 15, $6, 'inperson', 'staff', $4) RETURNING id::text`,
		fac, e.doctor, patient, completed, fmt.Sprint(seq*20), status)
}

func (e env) connect(t *testing.T, fac string, enabled bool, since time.Time) {
	t.Helper()
	c := domain.Connection{FacilityID: fac, OrganizationID: "org-" + fac[:4], ClientID: "client", Enabled: enabled, EnabledSince: &since}
	if err := e.st.SaveConnection(context.Background(), c, []byte("sealed"), e.doctor); err != nil {
		t.Fatal(err)
	}
}

func TestConnection(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if _, _, err := e.st.Connection(ctx, e.facA); !errors.Is(err, domain.ErrNotConnected) {
		t.Fatalf("want ErrNotConnected, got %v", err)
	}
	e.connect(t, e.facA, false, time.Now())
	if err := e.st.RecordCheck(ctx, e.facA, true, time.Now()); err != nil {
		t.Fatal(err)
	}
	c, sealed, err := e.st.Connection(ctx, e.facA)
	if err != nil || string(sealed) != "sealed" || c.LastCheckOK == nil || !*c.LastCheckOK {
		t.Fatalf("%+v %q %v", c, sealed, err)
	}
	// The same credentials keep the last check; new ones clear it.
	if err := e.st.SaveConnection(ctx, domain.Connection{FacilityID: e.facA, OrganizationID: c.OrganizationID, ClientID: "client"}, []byte("sealed"), e.doctor); err != nil {
		t.Fatal(err)
	}
	if c, _, _ := e.st.Connection(ctx, e.facA); c.LastCheckOK == nil {
		t.Fatal("an unchanged connection lost its last check")
	}
	if err := e.st.SaveConnection(ctx, domain.Connection{FacilityID: e.facA, OrganizationID: c.OrganizationID, ClientID: "client"}, []byte("other"), e.doctor); err != nil {
		t.Fatal(err)
	}
	if c, _, _ := e.st.Connection(ctx, e.facA); c.LastCheckOK != nil {
		t.Fatal("new credentials kept the old check")
	}
	if _, _, err := e.st.Connection(ctx, e.facB); !errors.Is(err, domain.ErrNotConnected) {
		t.Fatalf("another facility sees the connection: %v", err)
	}
}

func TestEnqueueAndSend(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	e.connect(t, e.facA, true, now.Add(-time.Hour))
	e.connect(t, e.facB, false, now.Add(-time.Hour))

	withNIK := e.patient(t, e.facA, "3174010101200001")
	noNIK := e.patient(t, e.facA, "")
	good := e.visit(t, e.facA, withNIK, "done", now)
	e.visit(t, e.facA, withNIK, "done", now.Add(-3*time.Hour)) // finished before the connector was turned on
	e.visit(t, e.facA, withNIK, "cancelled", now)
	e.visit(t, e.facA, noNIK, "done", now)
	e.visit(t, e.facB, e.patient(t, e.facB, "3174010101200002"), "done", now) // connection off
	e.exec(t, `INSERT INTO diagnoses (facility_id, appointment_id, patient_id, kind, code, title, since) VALUES ($1, $2, $3, 'primary', 'J00', 'x', current_date)`, e.facA, good, withNIK)

	n, err := e.st.Enqueue(ctx, e.facA, 100)
	if err != nil || n != 1 {
		t.Fatalf("want 1 queued, got %d %v", n, err)
	}
	if n, _ := e.st.Enqueue(ctx, e.facA, 100); n != 0 {
		t.Fatalf("queued twice: %d", n)
	}
	if n, _ := e.st.Enqueue(ctx, e.facB, 100); n != 0 {
		t.Fatalf("a disabled connection queued %d", n)
	}

	jobs, err := e.st.Claim(ctx, e.facA, 10, time.Minute)
	if err != nil || len(jobs) != 1 || jobs[0].AppointmentID != good {
		t.Fatalf("%+v %v", jobs, err)
	}
	if again, _ := e.st.Claim(ctx, e.facA, 10, time.Minute); len(again) != 0 {
		t.Fatal("a leased job was handed out twice")
	}
	if other, _ := e.st.Claim(ctx, e.facB, 10, time.Minute); len(other) != 0 {
		t.Fatal("claimed across facilities")
	}
	v, err := e.st.Visit(ctx, e.facA, good)
	if err != nil || v.NIK != "3174010101200001" || len(v.Diagnoses) != 1 || v.Diagnoses[0].Code != "J00" {
		t.Fatalf("%+v %v", v, err)
	}
	if _, err := e.st.Visit(ctx, e.facB, good); err == nil {
		t.Fatal("read a visit of another facility")
	}

	if err := e.st.SaveIHS(ctx, e.facA, withNIK, "P1"); err != nil {
		t.Fatal(err)
	}
	if ihs, _ := e.st.IHS(ctx, e.facA, withNIK); ihs != "P1" {
		t.Fatalf("ihs %q", ihs)
	}
	if ihs, _ := e.st.IHS(ctx, e.facB, withNIK); ihs != "" {
		t.Fatalf("ihs leaked to another facility: %q", ihs)
	}

	if err := e.st.MarkRetry(ctx, jobs[0].ID, domain.CodeUnavailable, time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := e.st.MarkFailed(ctx, jobs[0].ID, domain.CodeRejected); err != nil {
		t.Fatal(err)
	}
	q, _ := e.st.QueueCounts(ctx, e.facA)
	fs, _ := e.st.Failures(ctx, e.facA, 10)
	if q != (domain.Queue{Failed: 1}) || len(fs) != 1 || fs[0].Code != domain.CodeRejected || fs[0].Attempts != 2 {
		t.Fatalf("%+v %+v", q, fs)
	}
	if n, _ := e.st.RetryFailed(ctx, e.facB); n != 0 {
		t.Fatal("retried another facility's failures")
	}
	if n, err := e.st.RetryFailed(ctx, e.facA); err != nil || n != 1 {
		t.Fatalf("%d %v", n, err)
	}
	jobs, _ = e.st.Claim(ctx, e.facA, 10, time.Minute)
	if len(jobs) != 1 || jobs[0].Attempts != 0 {
		t.Fatalf("%+v", jobs)
	}
	if err := e.st.MarkSent(ctx, jobs[0].ID, "enc-1"); err != nil {
		t.Fatal(err)
	}
	if q, _ := e.st.QueueCounts(ctx, e.facA); q != (domain.Queue{Sent: 1}) {
		t.Fatalf("%+v", q)
	}
	recent, err := e.st.RecentSent(ctx, e.facA, 10)
	if err != nil || len(recent) != 1 || recent[0].AppointmentID != good || recent[0].EncounterID != "enc-1" || recent[0].At.IsZero() {
		t.Fatalf("recent: %+v %v", recent, err)
	}
	if other, _ := e.st.RecentSent(ctx, e.facB, 10); len(other) != 0 {
		t.Fatal("recent leaked to another facility")
	}
	ids, _ := e.st.FacilitiesWithWork(ctx)
	if len(ids) != 1 || ids[0] != e.facA {
		t.Fatalf("%v", ids)
	}
}

func TestPractitionersAndLocation(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.connect(t, e.facA, true, time.Now())
	e.exec(t, `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, 'doctor')`, e.doctor, e.facA)
	nurse := e.one(t, `INSERT INTO users (email, full_name, password_hash) VALUES ('n@example.test', 'Ns. Sari', 'x') RETURNING id::text`)
	e.exec(t, `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, 'nurse')`, nurse, e.facA)

	ps, err := e.st.Practitioners(ctx, e.facA)
	if err != nil || len(ps) != 1 || ps[0].UserID != e.doctor || ps[0].HasNIK {
		t.Fatalf("%+v %v", ps, err)
	}
	if err := e.st.SavePractitionerNIK(ctx, e.facA, nurse, []byte("x")); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("a nurse is not a practitioner: %v", err)
	}
	if err := e.st.SavePractitionerNIK(ctx, e.facB, e.doctor, []byte("x")); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("a doctor of another facility: %v", err)
	}
	if err := e.st.SavePractitionerNIK(ctx, e.facA, e.doctor, []byte("sealed-1")); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SavePractitionerIHS(ctx, e.facA, e.doctor, "10006926841"); err != nil {
		t.Fatal(err)
	}
	enc, ihs, err := e.st.PractitionerNIK(ctx, e.facA, e.doctor)
	if err != nil || string(enc) != "sealed-1" || ihs != "10006926841" {
		t.Fatalf("%q %q %v", enc, ihs, err)
	}
	// A new NIK forgets the cached IHS number.
	if err := e.st.SavePractitionerNIK(ctx, e.facA, e.doctor, []byte("sealed-2")); err != nil {
		t.Fatal(err)
	}
	if _, ihs, _ := e.st.PractitionerNIK(ctx, e.facA, e.doctor); ihs != "" {
		t.Fatalf("stale ihs %q", ihs)
	}
	if _, _, err := e.st.PractitionerNIK(ctx, e.facB, e.doctor); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("read across facilities: %v", err)
	}
	if ps, _ := e.st.Practitioners(ctx, e.facA); !ps[0].HasNIK {
		t.Fatal("has_nik not shown")
	}

	l, err := e.st.Location(ctx, e.facA)
	if err != nil || l.ID != "" || l.Name != "A" {
		t.Fatalf("%+v %v", l, err)
	}
	if err := e.st.SaveLocationID(ctx, e.facA, "loc-1"); err != nil {
		t.Fatal(err)
	}
	if l, _ := e.st.Location(ctx, e.facA); l.ID != "loc-1" {
		t.Fatalf("%+v", l)
	}
	// Another organisation means another Location.
	if err := e.st.SaveConnection(ctx, domain.Connection{FacilityID: e.facA, OrganizationID: "other-org", ClientID: "client", Enabled: true}, []byte("sealed"), e.doctor); err != nil {
		t.Fatal(err)
	}
	if l, _ := e.st.Location(ctx, e.facA); l.ID != "" {
		t.Fatalf("the location of the old organisation was kept: %+v", l)
	}
}

func TestKYCStore(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.exec(t, `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, 'doctor')`, e.doctor, e.facA)
	withNIK, without := e.patient(t, e.facA, "3174011003220001"), e.patient(t, e.facA, "")
	if name, nik, err := e.st.PatientIdentity(ctx, e.facA, withNIK); err != nil || name != "Pasien Uji" || nik != "3174011003220001" {
		t.Fatalf("%q %q %v", name, nik, err)
	}
	if _, nik, err := e.st.PatientIdentity(ctx, e.facA, without); err != nil || nik != "" {
		t.Fatalf("%q %v", nik, err)
	}
	if _, _, err := e.st.PatientIdentity(ctx, e.facB, withNIK); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("another facility's patient: %v", err)
	}
	e.exec(t, `UPDATE patients SET archived_at = now() WHERE id = $1`, without)
	if _, _, err := e.st.PatientIdentity(ctx, e.facA, without); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("archived patient: %v", err)
	}
	if n, err := e.st.UserName(ctx, e.facA, e.doctor); err != nil || n != "dr. Anindya" {
		t.Fatalf("%q %v", n, err)
	}
	if _, err := e.st.UserName(ctx, e.facB, e.doctor); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("a member of another facility: %v", err)
	}
	if err := e.st.SaveKYCSession(ctx, e.facA, withNIK, e.doctor, "P1", []byte("sealed"), time.Now().Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n := e.one(t, `SELECT count(*)::text FROM satusehat_kyc_sessions WHERE facility_id = $1 AND patient_id = $2`, e.facA, withNIK); n != "1" {
		t.Fatalf("rows: %s", n)
	}
}
