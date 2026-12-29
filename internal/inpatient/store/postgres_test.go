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

	"github.com/sangmul/medikmu-backend/internal/inpatient/domain"
	"github.com/sangmul/medikmu-backend/internal/inpatient/store"
	"github.com/sangmul/medikmu-backend/internal/platform/dbtest"
)

// newStore runs against a real Postgres (TEST_DATABASE_URL) in a throwaway schema with every migration applied.
func newStore(t *testing.T) (st *store.Postgres, pool *pgxpool.Pool, facA, facB string) {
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
	pool, err = pgxpool.NewWithConfig(ctx, cfg)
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
	for _, dst := range []*string{&facA, &facB} {
		if err := pool.QueryRow(ctx, `INSERT INTO facilities (name, kind) VALUES ('Klinik', 'clinic') RETURNING id`).Scan(dst); err != nil {
			t.Fatal(err)
		}
	}
	return store.New(pool), pool, facA, facB
}

func TestSaveCreatesAndShrinksBeds(t *testing.T) {
	st, pool, a, _ := newStore(t)
	ctx := context.Background()
	s, err := st.Save(ctx, a, "", domain.SettingsInput{Enabled: true, OnDutyConfirmed: true, BedCount: 12})
	if err != nil || s.BedCount != 12 || !s.Enabled {
		t.Fatalf("save = %+v err=%v", s, err)
	}
	beds, _ := st.Beds(ctx, a, domain.BedFilter{})
	if len(beds) != 12 || beds[0].Name != "A-01" || beds[10].Name != "B-01" || beds[11].Name != "B-02" {
		t.Fatalf("beds = %+v", beds)
	}
	if b, _ := st.Beds(ctx, a, domain.BedFilter{Ward: "B"}); len(b) != 2 {
		t.Fatalf("ward B = %d", len(b))
	}
	// A busy bed blocks shrinking below it, and the minimum is reported.
	if _, err := pool.Exec(ctx, `UPDATE beds SET status = 'occupied' WHERE facility_id = $1 AND name = 'A-08'`, a); err != nil {
		t.Fatal(err)
	}
	var biu *domain.BedsInUseError
	if _, err := st.Save(ctx, a, "", domain.SettingsInput{BedCount: 5}); !errors.As(err, &biu) || biu.Min != 8 {
		t.Fatalf("err = %v, want min 8", err)
	}
	if got, _ := st.Beds(ctx, a, domain.BedFilter{}); len(got) != 12 {
		t.Fatalf("a failed shrink must change nothing, have %d beds", len(got))
	}
	if _, err := st.Save(ctx, a, "", domain.SettingsInput{BedCount: 8}); err != nil {
		t.Fatalf("shrink to the busy bed: %v", err)
	}
	if got, _ := st.Beds(ctx, a, domain.BedFilter{}); len(got) != 8 {
		t.Fatalf("beds = %d, want 8", len(got))
	}
	if s, _ := st.Settings(ctx, a); s.BedCount != 8 {
		t.Fatalf("settings bed_count = %d", s.BedCount)
	}
}

func TestSettingsDefaultsAndIsolation(t *testing.T) {
	st, _, a, b := newStore(t)
	ctx := context.Background()
	if s, err := st.Settings(ctx, a); err != nil || s.Enabled || s.BedCount != 0 || s.FacilityID != a {
		t.Fatalf("defaults = %+v err=%v", s, err)
	}
	if _, err := st.Save(ctx, a, "", domain.SettingsInput{Enabled: true, BedCount: 3}); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.Beds(ctx, b, domain.BedFilter{}); len(got) != 0 {
		t.Fatalf("facility B sees %d beds of A", len(got))
	}
	bedsA, _ := st.Beds(ctx, a, domain.BedFilter{})
	if _, err := st.MarkCleaned(ctx, b, bedsA[0].ID); !errors.Is(err, domain.ErrBedNotFound) {
		t.Fatalf("cleaned on a foreign bed: %v", err)
	}
	if _, err := st.SetOutOfService(ctx, b, bedsA[0].ID, true, "x"); !errors.Is(err, domain.ErrBedNotFound) {
		t.Fatalf("out of service on a foreign bed: %v", err)
	}
}

func TestBedTransitions(t *testing.T) {
	st, pool, a, _ := newStore(t)
	ctx := context.Background()
	if _, err := st.Save(ctx, a, "", domain.SettingsInput{Enabled: true, BedCount: 3}); err != nil {
		t.Fatal(err)
	}
	beds, _ := st.Beds(ctx, a, domain.BedFilter{})
	free, busy, dirty := beds[0].ID, beds[1].ID, beds[2].ID
	if _, err := pool.Exec(ctx, `UPDATE beds SET status = 'occupied' WHERE id = $1`, busy); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE beds SET status = 'cleaning' WHERE id = $1`, dirty); err != nil {
		t.Fatal(err)
	}
	if _, err := st.MarkCleaned(ctx, a, free); !errors.Is(err, domain.ErrBedNotCleaning) {
		t.Fatalf("cleaned on an available bed: %v", err)
	}
	if b, err := st.MarkCleaned(ctx, a, dirty); err != nil || b.Status != domain.StatusAvailable {
		t.Fatalf("cleaned = %+v err=%v", b, err)
	}
	if _, err := st.SetOutOfService(ctx, a, busy, true, "AC"); !errors.Is(err, domain.ErrBedOccupied) {
		t.Fatalf("out of service on an occupied bed: %v", err)
	}
	b, err := st.SetOutOfService(ctx, a, free, true, "AC broken")
	if err != nil || b.Status != domain.StatusOutOfService || b.Reason != "AC broken" {
		t.Fatalf("out of service = %+v err=%v", b, err)
	}
	if _, err := st.SetOutOfService(ctx, a, dirty, false, ""); !errors.Is(err, domain.ErrBedNotOutOfSvc) {
		t.Fatalf("bring back an in-service bed: %v", err)
	}
	if b, err := st.SetOutOfService(ctx, a, free, false, ""); err != nil || b.Status != domain.StatusAvailable || b.Reason != "" {
		t.Fatalf("back in service = %+v err=%v", b, err)
	}
}
