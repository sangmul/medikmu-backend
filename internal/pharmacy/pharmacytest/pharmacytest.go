// Package pharmacytest gives tests a real Postgres: a throwaway schema with every migration applied, two clinics and a few users.
// It is skipped when TEST_DATABASE_URL is not set.
package pharmacytest

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/platform/dbtest"
)

// Env is the fixture.
type Env struct {
	Pool       *pgxpool.Pool
	FacA, FacB string
	// Users of facility A by role: pharmacist, admin, staff, nurse, doctor, finance.
	Users map[string]string
}

// New builds the fixture.
func New(t *testing.T) *Env {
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
	_, here, _, _ := runtime.Caller(0)
	unlock := dbtest.Lock(ctx, t, url) // migrations (pg_trgm) must not run in parallel with other test processes
	files, err := filepath.Glob(filepath.Join(filepath.Dir(here), "../../../migrations/*.up.sql"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no migrations found: %v", err)
	}
	sort.Strings(files)
	for _, f := range files {
		sql, err := os.ReadFile(f) // #nosec G304 -- migration files found by Glob in the repo // #nosec G304 -- migration files found by Glob in the repo
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("apply %s: %v", f, err)
		}
	}
	unlock()
	e := &Env{Pool: pool, Users: map[string]string{}}
	for _, dst := range []*string{&e.FacA, &e.FacB} {
		if err := pool.QueryRow(ctx, `INSERT INTO facilities (name, kind) VALUES ('Klinik', 'clinic') RETURNING id::text`).Scan(dst); err != nil {
			t.Fatal(err)
		}
	}
	for _, role := range []string{"pharmacist", "admin", "staff", "nurse", "doctor", "finance"} {
		var id string
		if err := pool.QueryRow(ctx, `INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', $2) RETURNING id::text`, role+"@a.test", "User "+role).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1::uuid, $2::uuid, $3)`, id, e.FacA, role); err != nil {
			t.Fatal(err)
		}
		e.Users[role] = id
	}
	return e
}
