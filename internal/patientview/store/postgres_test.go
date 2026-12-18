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

	"github.com/sangmul/medikmu-backend/internal/patientview/store"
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
		_, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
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
