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

	"github.com/sangmul/medikmu-backend/internal/patientview/domain"
	"github.com/sangmul/medikmu-backend/internal/patientview/store"
	"github.com/sangmul/medikmu-backend/internal/platform/dbtest"
)

// newPool runs against a real Postgres (TEST_DATABASE_URL) in a throwaway schema with every migration applied.
func newPool(t *testing.T) *pgxpool.Pool {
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
	return pool
}

func TestViews(t *testing.T) {
	pool := newPool(t)
	ctx := context.Background()
	s := store.New(pool)
	var userA, userB string
	for dst, email := range map[*string]string{&userA: "a@x.test", &userB: "b@x.test"} {
		if err := pool.QueryRow(ctx, `INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', 'U') RETURNING id::text`, email).Scan(dst); err != nil {
			t.Fatal(err)
		}
	}
	const r1, r2 = "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"
	if got, err := s.Viewed(ctx, userA, nil); err != nil || len(got) != 0 {
		t.Fatalf("empty: %v %v", got, err)
	}
	at := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	if err := s.MarkViewed(ctx, userA, r1, at); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkViewed(ctx, userA, r1, at.Add(time.Hour)); err != nil { // the first open stays
		t.Fatalf("second mark: %v", err)
	}
	got, err := s.Viewed(ctx, userA, []string{r1, r2})
	if err != nil || !got[r1] || got[r2] {
		t.Errorf("user A: %v %v", got, err)
	}
	var viewed time.Time
	if err := pool.QueryRow(ctx, `SELECT viewed_at FROM lab_result_views WHERE user_id = $1`, userA).Scan(&viewed); err != nil || !viewed.Equal(at) {
		t.Errorf("viewed_at = %v, %v; want the first open %v", viewed, err, at)
	}
	if got, err := s.Viewed(ctx, userB, []string{r1}); err != nil || got[r1] {
		t.Errorf("another account must not see user A's views: %v %v", got, err)
	}
}

func TestMedicationData(t *testing.T) {
	pool := newPool(t)
	ctx := context.Background()
	s := store.New(pool)
	var user, member, fac, patient string
	if err := pool.QueryRow(ctx, `INSERT INTO users (email, password_hash, full_name) VALUES ('a@x.test', 'x', 'U') RETURNING id::text`).Scan(&user); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO family_members (user_id, full_name, relation, sex, birth_date) VALUES ($1, 'S', 'child', 'F', '2024-08-14') RETURNING id::text`, user).Scan(&member); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO facilities (name, kind, address, timezone) VALUES ('K', 'clinic', 'J', 'Asia/Jakarta') RETURNING id::text`).Scan(&fac); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, consent_at)
		VALUES ($1, 'RM-1', 'S', 'F', '2024-08-14', '0811', 'private', now()) RETURNING id::text`, fac).Scan(&patient); err != nil {
		t.Fatal(err)
	}
	const rx, item = "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"
	at := time.Date(2026, 11, 29, 12, 5, 0, 0, time.UTC)

	d := domain.DoseLog{ItemID: item, Date: "2026-11-29", Time: "19:00", TakenAt: at}
	for i := 0; i < 2; i++ { // idempotent
		if err := s.SetTaken(ctx, user, member, rx, d); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.Doses(ctx, member, "2026-11-29")
	if err != nil || len(got) != 1 || got[0].ItemID != item || got[0].Time != "19:00" || !got[0].TakenAt.Equal(at) {
		t.Fatalf("doses: %v %v", got, err)
	}
	if other, _ := s.Doses(ctx, member, "2026-11-30"); len(other) != 0 {
		t.Errorf("another day: %v", other)
	}
	if err := s.ClearTaken(ctx, member, item, "2026-11-29", "19:00"); err != nil {
		t.Fatal(err)
	}
	if err := s.ClearTaken(ctx, member, item, "2026-11-29", "19:00"); err != nil { // nothing to clear is fine
		t.Fatal(err)
	}
	if got, _ := s.Doses(ctx, member, "2026-11-29"); len(got) != 0 {
		t.Errorf("after clear: %v", got)
	}

	if r, err := s.Reminder(ctx, member); err != nil || r.Enabled || r.LeadMinutes != 10 {
		t.Errorf("default reminder: %+v %v", r, err)
	}
	for _, r := range []domain.Reminder{{Enabled: true, LeadMinutes: 15}, {Enabled: false, LeadMinutes: 0}} {
		if err := s.SetReminder(ctx, user, member, r); err != nil {
			t.Fatal(err)
		}
		if got, err := s.Reminder(ctx, member); err != nil || got != r {
			t.Errorf("reminder %+v: %+v %v", r, got, err)
		}
	}

	rf := domain.Refill{PrescriptionID: rx, FacilityID: fac, PatientID: patient, MemberID: member, UserID: user, Note: "n", PharmacyPickup: true}
	first, err := s.CreateRefill(ctx, rf)
	if err != nil || first.ID == "" || first.CreatedAt.IsZero() {
		t.Fatalf("refill: %+v %v", first, err)
	}
	if _, err := s.CreateRefill(ctx, rf); !errors.Is(err, domain.ErrRefillPending) {
		t.Errorf("second open refill: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE refill_requests SET status = 'approved' WHERE id = $1`, first.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateRefill(ctx, rf); err != nil {
		t.Errorf("a new request after the first was answered: %v", err)
	}
}
