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
	"github.com/sangmul/medikmu-backend/internal/schedule/domain"
	"github.com/sangmul/medikmu-backend/internal/schedule/slots"
	"github.com/sangmul/medikmu-backend/internal/schedule/store"
)

// newStore runs against a real Postgres (TEST_DATABASE_URL) in a throwaway schema with every migration applied.
// Skipped when the variable is not set.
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
	return store.New(pool), pool
}

func newFacility(t *testing.T, pool *pgxpool.Pool, tz string) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(context.Background(), `INSERT INTO facilities (name, kind, timezone) VALUES ('Klinik', 'clinic', $1) RETURNING id`, tz).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func newMember(t *testing.T, pool *pgxpool.Pool, facilityID, name, role string) string {
	t.Helper()
	var id string
	email := fmt.Sprintf("%s-%d@example.com", role, time.Now().UnixNano())
	if err := pool.QueryRow(context.Background(), `INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', $2) RETURNING id`, email, name).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(context.Background(), `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, $3)`, id, facilityID, role); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestDoctorLookup(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	facA, facB := newFacility(t, pool, "Asia/Makassar"), newFacility(t, pool, "Asia/Jakarta")
	doc := newMember(t, pool, facA, "dr. Tiara", "doctor")
	nurse := newMember(t, pool, facA, "Ners", "nurse")

	d, err := st.Doctor(ctx, facA, doc)
	if err != nil || d.Timezone != "Asia/Makassar" || d.SlotMinutes != 30 || d.Bookable {
		t.Fatalf("defaults: %+v %v", d, err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO doctor_profiles (facility_id, user_id, slot_minutes, bookable) VALUES ($1, $2, 45, true)`, facA, doc); err != nil {
		t.Fatal(err)
	}
	if d, _ = st.Doctor(ctx, facA, doc); d.SlotMinutes != 45 || !d.Bookable {
		t.Fatalf("profile: %+v", d)
	}
	for name, fn := range map[string]func() error{
		"nurse":          func() error { _, err := st.Doctor(ctx, facA, nurse); return err },
		"other facility": func() error { _, err := st.Doctor(ctx, facB, doc); return err },
		"malformed id":   func() error { _, err := st.Doctor(ctx, facA, "nope"); return err },
	} {
		if err := fn(); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestReplaceHoursRoundTripAndIsolation(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	facA, facB := newFacility(t, pool, "Asia/Jakarta"), newFacility(t, pool, "Asia/Jakarta")
	doc := newMember(t, pool, facA, "dr. Tiara", "doctor")
	// The same person is a doctor in B too: hours are per facility.
	if _, err := pool.Exec(ctx, `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, 'doctor')`, doc, facB); err != nil {
		t.Fatal(err)
	}

	if h, err := st.Hours(ctx, facA, doc); err != nil || len(h) != 0 {
		t.Fatalf("empty: %v %v", h, err)
	}
	week := []slots.HourRange{
		{Weekday: 1, StartMin: 8 * 60, EndMin: 12 * 60, Room: "Ruang 1"},
		{Weekday: 1, StartMin: 13*60 + 30, EndMin: 15 * 60},
		{Weekday: 0, StartMin: 9 * 60, EndMin: 10 * 60},
	}
	if err := st.ReplaceHours(ctx, facA, doc, week); err != nil {
		t.Fatal(err)
	}
	got, err := st.Hours(ctx, facA, doc)
	want := []slots.HourRange{week[2], week[0], week[1]} // ordered by weekday, start
	if err != nil || fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("hours = %+v, want %+v (%v)", got, want, err)
	}
	if h, _ := st.Hours(ctx, facB, doc); len(h) != 0 {
		t.Fatalf("facility B must not see A's hours: %+v", h)
	}

	// Full replacement, then clearing.
	if err := st.ReplaceHours(ctx, facA, doc, week[:1]); err != nil {
		t.Fatal(err)
	}
	if h, _ := st.Hours(ctx, facA, doc); len(h) != 1 {
		t.Fatalf("replace: %+v", h)
	}
	if err := st.ReplaceHours(ctx, facA, doc, nil); err != nil {
		t.Fatal(err)
	}
	if h, _ := st.Hours(ctx, facA, doc); len(h) != 0 {
		t.Fatalf("clear: %+v", h)
	}

	// A user who is not a doctor of the facility is not found, and nothing is written.
	nurse := newMember(t, pool, facA, "Ners", "nurse")
	if err := st.ReplaceHours(ctx, facA, nurse, week); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("nurse: %v", err)
	}
	if err := st.ReplaceHours(ctx, facB, nurse, week); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("other facility: %v", err)
	}
}

func TestHoursConstraints(t *testing.T) {
	_, pool := newStore(t)
	ctx := context.Background()
	fac := newFacility(t, pool, "Asia/Jakarta")
	doc := newMember(t, pool, fac, "dr. Tiara", "doctor")
	for name, sql := range map[string]string{
		"end before start": `INSERT INTO doctor_hours (facility_id, user_id, weekday, start_time, end_time) VALUES ($1, $2, 1, '10:00', '09:00')`,
		"weekday 7":        `INSERT INTO doctor_hours (facility_id, user_id, weekday, start_time, end_time) VALUES ($1, $2, 7, '08:00', '09:00')`,
	} {
		if _, err := pool.Exec(ctx, sql, fac, doc); err == nil {
			t.Errorf("%s: expected a constraint violation", name)
		}
	}
}

func leave(fac, doc, from, to string) domain.Leave {
	return domain.Leave{FacilityID: fac, DoctorID: doc, From: from, To: to, Type: "annual", Note: "n", CreatedAt: time.Date(2026, 11, 20, 8, 15, 0, 0, time.UTC)}
}

func TestLeaveOverlapConstraint(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	facA, facB := newFacility(t, pool, "Asia/Jakarta"), newFacility(t, pool, "Asia/Jakarta")
	doc := newMember(t, pool, facA, "dr. Tiara", "doctor")
	other := newMember(t, pool, facA, "dr. Lain", "doctor")
	if _, err := pool.Exec(ctx, `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, 'doctor')`, doc, facB); err != nil {
		t.Fatal(err)
	}

	first, err := st.CreateLeave(ctx, leave(facA, doc, "2026-12-20", "2026-12-25"))
	if err != nil || first.ID == "" || first.From != "2026-12-20" || first.To != "2026-12-25" || first.Type != "annual" || first.CreatedAt.IsZero() {
		t.Fatalf("create: %+v %v", first, err)
	}

	// Overlaps (inside, containing, sharing either inclusive edge) are rejected with the clashing leave.
	for _, p := range [][2]string{{"2026-12-22", "2026-12-23"}, {"2026-12-01", "2026-12-31"}, {"2026-12-25", "2026-12-28"}, {"2026-12-18", "2026-12-20"}} {
		_, err := st.CreateLeave(ctx, leave(facA, doc, p[0], p[1]))
		var oe *domain.LeaveOverlapError
		if !errors.As(err, &oe) || oe.From != "2026-12-20" || oe.To != "2026-12-25" {
			t.Errorf("%v: err = %v", p, err)
		}
	}
	// Adjacent days, another doctor, and the same doctor in another facility are all fine.
	for _, l := range []domain.Leave{leave(facA, doc, "2026-12-26", "2026-12-26"), leave(facA, doc, "2026-12-19", "2026-12-19"),
		leave(facA, other, "2026-12-20", "2026-12-25"), leave(facB, doc, "2026-12-20", "2026-12-25")} {
		if _, err := st.CreateLeave(ctx, l); err != nil {
			t.Errorf("%+v: %v", l, err)
		}
	}
	// Not a doctor of the facility.
	if _, err := st.CreateLeave(ctx, leave(facB, other, "2027-01-01", "2027-01-02")); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("non-member: %v", err)
	}
	// The database itself rejects overlaps and inverted ranges, whatever the service does.
	if _, err := pool.Exec(ctx, `INSERT INTO doctor_leaves (facility_id, user_id, from_date, to_date, type) VALUES ($1, $2, '2026-12-21', '2026-12-22', 'sick')`, facA, doc); err == nil {
		t.Error("raw overlapping insert must violate the exclusion constraint")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO doctor_leaves (facility_id, user_id, from_date, to_date, type) VALUES ($1, $2, '2027-02-02', '2027-02-01', 'sick')`, facA, doc); err == nil {
		t.Error("to before from must violate the check")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO doctor_leaves (facility_id, user_id, from_date, to_date, type) VALUES ($1, $2, '2027-03-01', '2028-03-02', 'sick')`, facA, doc); err == nil {
		t.Error("more than 366 days must violate the check")
	}
}

func TestLeaveOverlapIsRaceProof(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	fac := newFacility(t, pool, "Asia/Jakarta")
	doc := newMember(t, pool, fac, "dr. Tiara", "doctor")
	var wg sync.WaitGroup
	results := make([]error, 8)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, results[i] = st.CreateLeave(ctx, leave(fac, doc, "2026-12-20", "2026-12-25"))
		}()
	}
	wg.Wait()
	ok := 0
	for _, err := range results {
		var oe *domain.LeaveOverlapError
		switch {
		case err == nil:
			ok++
		case !errors.As(err, &oe):
			t.Errorf("unexpected error: %v", err)
		}
	}
	if ok != 1 {
		t.Fatalf("%d concurrent creates succeeded, want exactly 1", ok)
	}
}

func TestListGetDeleteLeaves(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	facA, facB := newFacility(t, pool, "Asia/Jakarta"), newFacility(t, pool, "Asia/Jakarta")
	doc := newMember(t, pool, facA, "dr. Tiara", "doctor")
	a, _ := st.CreateLeave(ctx, leave(facA, doc, "2026-11-01", "2026-11-05"))
	b, _ := st.CreateLeave(ctx, leave(facA, doc, "2026-12-24", "2026-12-26"))
	c, _ := st.CreateLeave(ctx, leave(facA, doc, "2027-01-10", "2027-01-12"))

	ids := func(ls []domain.Leave) string {
		s := ""
		for _, l := range ls {
			s += l.ID[:4] + ","
		}
		return s
	}
	for _, tc := range []struct {
		name     string
		from, to string
		want     []domain.Leave
	}{
		{"all", "", "", []domain.Leave{a, b, c}},
		{"from today onwards", "2026-12-01", "", []domain.Leave{b, c}},
		{"to bound", "", "2026-12-24", []domain.Leave{a, b}},
		{"window touches the edge", "2026-12-26", "2026-12-27", []domain.Leave{b}},
		{"window misses", "2026-12-27", "2027-01-09", nil},
	} {
		got, err := st.ListLeaves(ctx, facA, doc, tc.from, tc.to)
		if err != nil || ids(got) != ids(tc.want) {
			t.Errorf("%s: got %s want %s (%v)", tc.name, ids(got), ids(tc.want), err)
		}
	}
	if got, _ := st.ListLeaves(ctx, facB, doc, "", ""); len(got) != 0 {
		t.Errorf("facility B list: %+v", got)
	}

	if _, err := st.GetLeave(ctx, facB, b.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("B get: %v", err)
	}
	if _, err := st.GetLeave(ctx, facA, "not-a-uuid"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("malformed id: %v", err)
	}
	if err := st.DeleteLeave(ctx, facB, b.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("B delete: %v", err)
	}
	if got, err := st.GetLeave(ctx, facA, b.ID); err != nil || got.DoctorID != doc || got.Note != "n" {
		t.Errorf("get: %+v %v", got, err)
	}
	if err := st.DeleteLeave(ctx, facA, b.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteLeave(ctx, facA, b.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("second delete: %v", err)
	}
	// The freed period can be booked again.
	if _, err := st.CreateLeave(ctx, leave(facA, doc, "2026-12-24", "2026-12-26")); err != nil {
		t.Errorf("recreate: %v", err)
	}
}
