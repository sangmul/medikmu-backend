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

	"github.com/sangmul/medikmu-backend/internal/medicines/domain"
	"github.com/sangmul/medikmu-backend/internal/medicines/store"
	"github.com/sangmul/medikmu-backend/internal/platform/dbtest"
)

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

func sample(code string) domain.InfoImport {
	yes := true
	return domain.InfoImport{Code: code, BrandExamples: []string{"Brand A"}, Indications: "Fever and mild pain.", HowToTake: "After meals.",
		Warnings: []string{"Do not exceed the label."}, SideEffects: []string{"Nausea"}, Interactions: []domain.Interaction{{With: "Alcohol", Note: "Avoid."}},
		Storage: "Cool, dry place.", PregnancyCategory: "B", PrescriptionOnly: &yes, Source: "Test source"}
}

func TestPendingTextIsHiddenUntilReviewedAndReimportResetsReview(t *testing.T) {
	st, _ := newStore(t)
	ctx := context.Background()
	const code = "PARACETAMOL_SYR_120"

	m, err := st.Get(ctx, code)
	if err != nil || m.Info != nil {
		t.Fatalf("before import: info=%v err=%v", m.Info, err)
	}
	if err := st.Import(ctx, []domain.InfoImport{sample(code)}); err != nil {
		t.Fatal(err)
	}
	if m, _ = st.Get(ctx, code); m.Info != nil {
		t.Fatal("pending text must not be returned")
	}
	if p, _ := st.Pending(ctx); len(p) != 1 || p[0] != code {
		t.Fatalf("pending = %v", p)
	}

	if err := st.Approve(ctx, code, "Apt. Sari"); err != nil {
		t.Fatal(err)
	}
	m, _ = st.Get(ctx, code)
	if m.Info == nil || m.Info.Indications != "Fever and mild pain." || m.Info.Source != "Test source" || len(m.Info.Interactions) != 1 ||
		m.Info.PrescriptionOnly == nil || !*m.Info.PrescriptionOnly {
		t.Fatalf("reviewed info = %+v", m.Info)
	}
	rows, err := st.List(ctx, domain.Query{Q: "paracetamol", Limit: 5})
	if err != nil || len(rows) == 0 || rows[0].Info == nil {
		t.Fatalf("list should carry reviewed info: %v %v", rows, err)
	}

	changed := sample(code)
	changed.Indications = "Changed text."
	if err := st.Import(ctx, []domain.InfoImport{changed}); err != nil {
		t.Fatal(err)
	}
	if m, _ = st.Get(ctx, code); m.Info != nil {
		t.Fatal("changed text must go back to pending")
	}
}

func TestImportRejectsUnknownCodeAndRollsBack(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	err := st.Import(ctx, []domain.InfoImport{sample("PARACETAMOL_SYR_120"), sample("NO_SUCH_MEDICINE")})
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM medicine_info`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("rows after failed batch = %d, %v", n, err)
	}
	if err := st.Approve(ctx, "PARACETAMOL_SYR_120", "Apt. Sari"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("approve without import: %v", err)
	}
}

func TestDatabaseRefusesReviewedWithoutReviewer(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	if err := st.Import(ctx, []domain.InfoImport{sample("PARACETAMOL_SYR_120")}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE medicine_info SET review_status = 'reviewed'`); err == nil {
		t.Fatal("reviewed without reviewer must violate the check constraint")
	}
}
