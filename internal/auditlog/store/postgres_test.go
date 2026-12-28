package store_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/auditlog/domain"
	"github.com/sangmul/medikmu-backend/internal/auditlog/store"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/dbtest"
)

// newStore runs against a real Postgres (TEST_DATABASE_URL) in a throwaway schema with every migration applied.
func newStore(t *testing.T) (*store.Postgres, *pgxpool.Pool) {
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
	return store.New(pool), pool
}

type world struct {
	pool               *pgxpool.Pool
	f1, f2             string
	admin, staff, ex   string
	patient1, patient2 string
	base               time.Time
}

func str(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) string {
	t.Helper()
	var s string
	if err := pool.QueryRow(context.Background(), sql, args...).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func setup(t *testing.T, pool *pgxpool.Pool) *world {
	t.Helper()
	ctx := context.Background()
	w := &world{pool: pool, base: time.Date(2026, 11, 29, 8, 0, 0, 0, time.UTC),
		patient1: "a1111111-1111-4111-8111-111111111111", patient2: "a2222222-2222-4222-8222-222222222222"}
	user := func(name, email string) string {
		return str(t, pool, `INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', $2) RETURNING id`, email, name)
	}
	w.admin, w.staff, w.ex = user("Ani Admin", "ani@example.com"), user("Budi Hartono", "budi@example.com"), user("Citra Mantan", "citra@example.com")
	w.f1 = str(t, pool, `INSERT INTO facilities (name, kind) VALUES ('Klinik Satu', 'clinic') RETURNING id`)
	w.f2 = str(t, pool, `INSERT INTO facilities (name, kind) VALUES ('Klinik Dua', 'clinic') RETURNING id`)
	for _, m := range [][3]string{{w.admin, w.f1, "admin"}, {w.staff, w.f1, "staff"}, {w.admin, w.f2, "admin"}} {
		if _, err := pool.Exec(ctx, `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, $3)`, m[0], m[1], m[2]); err != nil {
			t.Fatal(err)
		}
	}
	return w
}

// row inserts an audit row with a fixed time (the recorder always uses now()).
func (w *world) row(t *testing.T, facility, actor, role, action, resource, patient string, at time.Time) {
	t.Helper()
	var p, a any
	if patient != "" {
		p = patient
	}
	if actor != "" {
		a = actor
	}
	if _, err := w.pool.Exec(context.Background(),
		`INSERT INTO audit_logs (facility_id, actor_id, actor_role, action, resource, patient_id, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		facility, a, role, action, resource, p, at); err != nil {
		t.Fatal(err)
	}
}

func actions(es []domain.Entry) []string {
	var out []string
	for _, e := range es {
		out = append(out, e.Action)
	}
	return out
}

func TestList_FacilityIsolationAndFilters(t *testing.T) {
	st, pool := newStore(t)
	w := setup(t, pool)
	ctx := context.Background()
	at := func(m int) time.Time { return w.base.Add(time.Duration(m) * time.Minute) }

	w.row(t, w.f1, w.staff, "staff", "bill.payment.create", "bill", w.patient1, at(1))
	w.row(t, w.f1, w.admin, "admin", "patient.read", "patient", w.patient1, at(2))
	w.row(t, w.f1, w.ex, "doctor", "bill.void", "bill", "", at(3))
	w.row(t, w.f2, w.admin, "admin", "patient.read", "patient", w.patient1, at(4)) // other facility, same patient id
	w.row(t, w.f2, w.admin, "admin", "bill.secret.other.facility", "bill", w.patient2, at(5))

	f := domain.Filter{FacilityID: w.f1}
	got, err := st.List(ctx, f, nil, 50)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"bill.void", "patient.read", "bill.payment.create"}; fmt.Sprint(actions(got)) != fmt.Sprint(want) {
		t.Fatalf("newest first, own facility only: got %v want %v", actions(got), want)
	}
	for _, e := range got {
		if e.Action == "bill.secret.other.facility" {
			t.Fatal("leaked another facility's entry")
		}
	}
	// A known patient_id of another facility never surfaces entries of that facility.
	f.PatientID = w.patient2
	if got, _ := st.List(ctx, f, nil, 50); len(got) != 0 {
		t.Fatalf("patient filter leaked across facilities: %v", actions(got))
	}
	f.PatientID = w.patient1
	if got, _ := st.List(ctx, f, nil, 50); len(got) != 2 {
		t.Fatalf("patient filter: %v", actions(got))
	}

	// Names are resolved live; a removed member shows the former-member label.
	byAction := map[string]domain.Entry{}
	all, _ := st.List(ctx, domain.Filter{FacilityID: w.f1}, nil, 50)
	for _, e := range all {
		byAction[e.Action] = e
	}
	if e := byAction["bill.payment.create"]; e.Actor.Name != "Budi Hartono" || e.Actor.Role != "staff" || e.Actor.UserID != w.staff {
		t.Fatalf("actor: %+v", e.Actor)
	}
	if e := byAction["bill.void"]; e.Actor.Name != domain.FormerMember {
		t.Fatalf("former member: %+v", e.Actor)
	}
	if e := byAction["patient.read"]; e.PatientID != w.patient1 {
		t.Fatalf("patient id: %+v", e)
	}

	cases := []struct {
		name string
		f    domain.Filter
		want int
	}{
		{"prefix", domain.Filter{Action: "bill."}, 2},
		{"exact", domain.Filter{Action: "patient.read"}, 1},
		{"not a prefix without dot", domain.Filter{Action: "bill"}, 0},
		{"role", domain.Filter{Role: "admin"}, 1},
		{"actor", domain.Filter{ActorID: w.staff}, 1},
		{"resource type", domain.Filter{ResourceType: "patient"}, 1},
		{"q on action", domain.Filter{Q: "void"}, 1},
		{"q on actor name", domain.Filter{Q: "hartono"}, 1},
		{"q is not a pattern", domain.Filter{Q: "%"}, 0},
		{"from", domain.Filter{From: ptr(at(2))}, 2},
		{"to is exclusive", domain.Filter{To: ptr(at(2))}, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.f.FacilityID = w.f1
			got, err := st.List(ctx, c.f, nil, 50)
			if err != nil || len(got) != c.want {
				t.Fatalf("got %v (%v), want %d", actions(got), err, c.want)
			}
			if n, err := st.Count(ctx, c.f, 100); err != nil || n != c.want {
				t.Fatalf("count %d (%v), want %d", n, err, c.want)
			}
		})
	}
}

func ptr(t time.Time) *time.Time { return &t }

func TestKeysetPaginationIsStableUnderInserts(t *testing.T) {
	st, pool := newStore(t)
	w := setup(t, pool)
	ctx := context.Background()
	for i := 1; i <= 5; i++ {
		w.row(t, w.f1, w.admin, "admin", fmt.Sprintf("x.n%d", i), "x", "", w.base.Add(time.Duration(i)*time.Minute))
	}
	f := domain.Filter{FacilityID: w.f1}
	page1, _ := st.List(ctx, f, nil, 2)
	if fmt.Sprint(actions(page1)) != "[x.n5 x.n4]" {
		t.Fatalf("page 1: %v", actions(page1))
	}
	// New entries arrive between pages: they are newer, so they must not shift page 2.
	w.row(t, w.f1, w.admin, "admin", "x.new", "x", "", w.base.Add(time.Hour))
	last := page1[1]
	page2, _ := st.List(ctx, f, &domain.Cursor{At: last.At, ID: last.ID}, 2)
	if fmt.Sprint(actions(page2)) != "[x.n3 x.n2]" {
		t.Fatalf("page 2 shifted: %v", actions(page2))
	}
}

func TestSignInEventsOfCurrentStaffAreInTheFeed(t *testing.T) {
	st, pool := newStore(t)
	w := setup(t, pool)
	ctx := context.Background()
	event := func(user, kind, ip string) {
		if _, err := pool.Exec(ctx, `INSERT INTO auth_events (user_id, kind, ip) VALUES ($1, $2, $3)`, user, kind, ip); err != nil {
			t.Fatal(err)
		}
	}
	event(w.staff, "sign_in", "103.28.12.4")
	event(w.staff, "sign_in_failed", "103.28.12.4")
	event(w.staff, "password_changed", "103.28.12.4") // not a sign-in: excluded
	event(w.ex, "sign_in", "10.0.0.9")                // not a member: excluded

	got, err := st.List(ctx, domain.Filter{FacilityID: w.f1, Action: "auth."}, nil, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("want 2 sign-in entries, got %v", actions(got))
	}
	for _, e := range got {
		if e.Actor.UserID != w.staff || e.Actor.Name != "Budi Hartono" || e.Actor.Role != "staff" || e.IP != "103.28.12.4" {
			t.Fatalf("sign-in entry: %+v", e)
		}
	}
	// Another facility's admin does not see them.
	if other, _ := st.List(ctx, domain.Filter{FacilityID: w.f2, Action: "auth."}, nil, 50); len(other) != 0 {
		t.Fatalf("sign-ins leaked to a facility the user is not in: %v", actions(other))
	}
}

func TestRecorderFillsRoleIPAndPatient_AndLogIsAppendOnly(t *testing.T) {
	st, pool := newStore(t)
	w := setup(t, pool)
	ctx := authctx.WithClientIP(authctx.With(context.Background(), authctx.Principal{UserID: w.admin, FacilityID: w.f1, Role: "admin"}), "203.0.113.7")
	rec := audit.NewPostgres(pool)
	if err := rec.Record(ctx, audit.Entry{FacilityID: w.f1, ActorID: w.admin, Action: "patient.read", Resource: "patient", ResourceID: w.patient1}); err != nil {
		t.Fatal(err)
	}
	if err := rec.Record(ctx, audit.Entry{FacilityID: w.f1, ActorID: w.admin, Action: "audit.export", Resource: "audit_log", Metadata: map[string]any{"rows": 12}}); err != nil {
		t.Fatal(err)
	}
	got, _ := st.List(context.Background(), domain.Filter{FacilityID: w.f1}, nil, 10)
	byAction := map[string]domain.Entry{}
	for _, e := range got {
		byAction[e.Action] = e
	}
	if e := byAction["patient.read"]; e.Actor.Role != "admin" || e.IP != "203.0.113.7" || e.PatientID != w.patient1 {
		t.Fatalf("recorder defaults: %+v", e)
	}
	if e := byAction["audit.export"]; e.Metadata["rows"] != float64(12) {
		t.Fatalf("metadata: %+v", e.Metadata)
	}

	// Append-only is enforced by the database.
	if _, err := pool.Exec(context.Background(), `UPDATE audit_logs SET action = 'tampered'`); err == nil {
		t.Fatal("UPDATE on audit_logs must be rejected")
	}
	if _, err := pool.Exec(context.Background(), `DELETE FROM audit_logs`); err == nil {
		t.Fatal("DELETE on audit_logs must be rejected")
	}
}

func TestInsertEventAndStream(t *testing.T) {
	st, pool := newStore(t)
	w := setup(t, pool)
	ctx := context.Background()
	id, err := st.Insert(ctx, domain.NewEvent{FacilityID: w.f1, ActorID: w.staff, ActorRole: "staff", IP: "1.2.3.4",
		Action: "report.export", ResourceType: "report", ResourceID: "immunization_register", Metadata: map[string]any{"from": "2026-11-01"}})
	if err != nil || id == "" {
		t.Fatalf("insert: %q %v", id, err)
	}
	var n int
	if err := st.Stream(ctx, domain.Filter{FacilityID: w.f1}, 10, func(e domain.Entry) error {
		n++
		if e.ID != id || e.Actor.Name != "Budi Hartono" || e.Metadata["from"] != "2026-11-01" || e.IP != "1.2.3.4" {
			t.Fatalf("streamed entry: %+v", e)
		}
		return nil
	}); err != nil || n != 1 {
		t.Fatalf("stream: n=%d err=%v", n, err)
	}
	if c, _ := st.Count(ctx, domain.Filter{FacilityID: w.f2}, 10); c != 0 {
		t.Fatalf("event leaked to another facility: %d", c)
	}
}
