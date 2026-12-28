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

	"github.com/sangmul/medikmu-backend/internal/doctors/domain"
	"github.com/sangmul/medikmu-backend/internal/doctors/store"
	"github.com/sangmul/medikmu-backend/internal/platform/dbtest"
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

func newFacility(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(context.Background(), `INSERT INTO facilities (name, kind) VALUES ('Klinik', 'clinic') RETURNING id`).Scan(&id); err != nil {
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

func profile() domain.Profile {
	return domain.Profile{
		Phone: "+6281211223344", Specialty: "pediatrics", Title: "Pediatrician", Bio: "Child health.",
		STRNumber: "3174012345678901", STRExpiry: "2029-05-30", SIPNumber: "503/0881/SIP-D/2024", SIPExpiry: "2029-06-30",
		SlotMinutes: 20, FeeInPersonIDR: 150000, FeeVideoIDR: 120000, Bookable: true, ListedPublicly: true,
	}
}

func TestDefaultsSaveAndReadBack(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	fac := newFacility(t, pool)
	doc := newMember(t, pool, fac, "dr. Tiara Dewi", "doctor")
	newMember(t, pool, fac, "Ners Ani", "nurse")

	d, err := st.Get(ctx, fac, doc)
	if err != nil || d.Specialty != "general_practice" || d.SlotMinutes != 30 || d.Bookable || !d.UpdatedAt.IsZero() || d.Email == "" {
		t.Fatalf("defaults: %v %+v", err, d)
	}
	at := time.Date(2026, 11, 20, 8, 15, 0, 0, time.UTC)
	saved, err := st.Save(ctx, fac, doc, profile(), at)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Profile != profile() || !saved.UpdatedAt.Equal(at) {
		t.Fatalf("saved: %+v", saved)
	}
	// Second save replaces (upsert) and clears the optional dates.
	p := profile()
	p.STRExpiry, p.SIPExpiry, p.Bookable = "", "", false
	again, err := st.Save(ctx, fac, doc, p, at.Add(time.Hour))
	if err != nil || again.Profile != p {
		t.Fatalf("replace: %v %+v", err, again)
	}
	var rows int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM doctor_profiles`).Scan(&rows)
	if rows != 1 {
		t.Fatalf("upsert created %d rows", rows)
	}
}

func TestListOrderFilterAndPaging(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	fac := newFacility(t, pool)
	b := newMember(t, pool, fac, "dr. budi", "doctor")
	a := newMember(t, pool, fac, "dr. Ani", "doctor")
	c := newMember(t, pool, fac, "dr. Citra", "doctor")
	newMember(t, pool, fac, "Admin", "admin")
	if _, err := st.Save(ctx, fac, c, profile(), time.Now()); err != nil {
		t.Fatal(err)
	}

	all, err := st.List(ctx, fac, domain.ListFilter{Limit: 10})
	if err != nil || len(all) != 3 || all[0].UserID != a || all[1].UserID != b || all[2].UserID != c {
		t.Fatalf("order (case-insensitive by name): %v %+v", err, all)
	}
	yes := true
	for name, f := range map[string]domain.ListFilter{
		"specialty": {Specialty: "pediatrics", Limit: 10},
		"bookable":  {Bookable: &yes, Limit: 10},
		"query":     {Query: "citr", Limit: 10},
	} {
		got, err := st.List(ctx, fac, f)
		if err != nil || len(got) != 1 || got[0].UserID != c {
			t.Fatalf("%s: %v %+v", name, err, got)
		}
	}
	if got, _ := st.List(ctx, fac, domain.ListFilter{Query: "%", Limit: 10}); len(got) != 0 {
		t.Fatalf("wildcard must be literal: %+v", got)
	}
	got, err := st.List(ctx, fac, domain.ListFilter{Specialty: "general_practice", Limit: 10})
	if err != nil || len(got) != 2 {
		t.Fatalf("default specialty filter: %v %+v", err, got)
	}
	// Keyset paging.
	p1, _ := st.List(ctx, fac, domain.ListFilter{Limit: 2})
	if len(p1) != 3 {
		t.Fatalf("limit+1 rows expected, got %d", len(p1))
	}
	p2, err := st.List(ctx, fac, domain.ListFilter{Limit: 2, Cursor: &domain.Cursor{Name: "dr. budi", ID: b}})
	if err != nil || len(p2) != 1 || p2[0].UserID != c {
		t.Fatalf("page 2: %v %+v", err, p2)
	}
}

func TestFacilityIsolationAndRemovedMember(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	facA, facB := newFacility(t, pool), newFacility(t, pool)
	docA := newMember(t, pool, facA, "dr. A", "doctor")
	nurse := newMember(t, pool, facA, "Ners", "nurse")
	docB := newMember(t, pool, facB, "dr. B", "doctor")
	if _, err := st.Save(ctx, facA, docA, profile(), time.Now()); err != nil {
		t.Fatal(err)
	}

	if _, err := st.Get(ctx, facB, docA); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("B reads A's doctor: %v", err)
	}
	if _, err := st.Save(ctx, facB, docA, profile(), time.Now()); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("B saves A's doctor: %v", err)
	}
	if _, err := st.Save(ctx, facA, nurse, profile(), time.Now()); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("saving a non-doctor: %v", err)
	}
	if got, _ := st.List(ctx, facB, domain.ListFilter{Limit: 10}); len(got) != 1 || got[0].UserID != docB {
		t.Fatalf("B's list: %+v", got)
	}
	// The same person as doctor in two facilities has one profile each.
	if _, err := pool.Exec(ctx, `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, 'doctor')`, docA, facB); err != nil {
		t.Fatal(err)
	}
	other := profile()
	other.Specialty = "cardiology"
	if _, err := st.Save(ctx, facB, docA, other, time.Now()); err != nil {
		t.Fatal(err)
	}
	if d, _ := st.Get(ctx, facA, docA); d.Specialty != "pediatrics" {
		t.Fatalf("A's profile changed by B: %+v", d)
	}

	// Removing the membership hides the profile but keeps the row.
	if _, err := pool.Exec(ctx, `DELETE FROM memberships WHERE facility_id = $1 AND user_id = $2`, facA, docA); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Get(ctx, facA, docA); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("removed member visible: %v", err)
	}
	var rows int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM doctor_profiles WHERE facility_id = $1`, facA).Scan(&rows)
	if rows != 1 {
		t.Fatalf("profile row must be kept, found %d", rows)
	}
}

func TestConstraints(t *testing.T) {
	_, pool := newStore(t)
	ctx := context.Background()
	fac := newFacility(t, pool)
	doc := newMember(t, pool, fac, "dr. A", "doctor")
	for name, set := range map[string]string{
		"specialty": `specialty = 'wizard'`, "slot": `slot_minutes = 25`, "fee": `fee_video_idr = -1`,
	} {
		if _, err := pool.Exec(ctx, `INSERT INTO doctor_profiles (facility_id, user_id) VALUES ($1, $2)`, fac, doc); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE doctor_profiles SET `+set+` WHERE user_id = $1`, doc); err == nil {
			t.Fatalf("%s: check constraint missing", name)
		}
		_, _ = pool.Exec(ctx, `DELETE FROM doctor_profiles`)
	}
}

func TestCredentialsReadThroughFromPractitioner(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	fac := newFacility(t, pool)
	doc := newMember(t, pool, fac, "dr. Tiara Dewi", "doctor")
	if _, err := pool.Exec(ctx, `INSERT INTO practitioner_credentials (user_id, str_number, str_expiry, sip_number) VALUES ($1, '3174012345678901', '2029-05-30', 'SIP-1')`, doc); err != nil {
		t.Fatal(err)
	}
	// No facility profile row yet: the person-level credentials show.
	d, err := st.Get(ctx, fac, doc)
	if err != nil || d.STRNumber != "3174012345678901" || d.STRExpiry != "2029-05-30" || d.SIPNumber != "SIP-1" {
		t.Fatalf("read-through: %v %+v", err, d)
	}
	// A facility profile with its own number wins; a blank one still reads through.
	p := profile()
	p.STRNumber, p.STRExpiry, p.SIPNumber, p.SIPExpiry = "OWN-STR", "", "", ""
	p.Bookable = false
	d, err = st.Save(ctx, fac, doc, p, time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC))
	if err != nil || d.STRNumber != "OWN-STR" || d.SIPNumber != "SIP-1" || d.STRExpiry != "2029-05-30" {
		t.Fatalf("precedence: %v %+v", err, d)
	}
}
