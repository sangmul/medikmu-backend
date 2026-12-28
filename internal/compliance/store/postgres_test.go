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

	"github.com/sangmul/medikmu-backend/internal/compliance/domain"
	"github.com/sangmul/medikmu-backend/internal/compliance/store"
	"github.com/sangmul/medikmu-backend/internal/platform/dbtest"
)

// newStore runs against a real Postgres (TEST_DATABASE_URL) in a throwaway schema with every migration applied.
func newStore(t *testing.T) (st *store.Postgres, pool *pgxpool.Pool, facA, facB, user string) {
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
	pool, err = pgxpool.NewWithConfig(ctx, cfg)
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
	for _, dst := range []*string{&facA, &facB} {
		if err := pool.QueryRow(ctx, `INSERT INTO facilities (name, kind) VALUES ('Klinik', 'clinic') RETURNING id`).Scan(dst); err != nil {
			t.Fatal(err)
		}
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (email, full_name, password_hash) VALUES ('a@example.test', 'Admin', 'x') RETURNING id`).Scan(&user); err != nil {
		t.Fatal(err)
	}
	return store.New(pool), pool, facA, facB, user
}

func TestProfileRoundTripAndIsolation(t *testing.T) {
	st, _, a, b, u := newStore(t)
	ctx := context.Background()
	if _, found, err := st.Profile(ctx, a); err != nil || found {
		t.Fatalf("empty profile: found=%v err=%v", found, err)
	}
	in := domain.Profile{Inpatient: true, Beds: 8, Lab: true, Surgery: "minor", OpsLead: "Budi", WasteMOUUntil: "2027-06-30", Confirmed: map[string]bool{"sop": true}}
	if err := st.SaveProfile(ctx, a, u, in); err != nil {
		t.Fatal(err)
	}
	got, found, err := st.Profile(ctx, a)
	if err != nil || !found {
		t.Fatalf("profile: found=%v err=%v", found, err)
	}
	if got.Beds != 8 || got.WasteMOUUntil != "2027-06-30" || got.PermitDate != "" || !got.Confirmed["sop"] || got.Surgery != "minor" {
		t.Fatalf("round trip: %+v", got)
	}
	if _, found, _ := st.Profile(ctx, b); found {
		t.Fatal("facility B sees facility A's profile")
	}
	in.Beds = 9
	if err := st.SaveProfile(ctx, a, u, in); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := st.Profile(ctx, a); got.Beds != 9 {
		t.Fatalf("update: %+v", got)
	}
}

func TestDocsSaveDeleteIsolation(t *testing.T) {
	st, _, a, b, u := newStore(t)
	ctx := context.Background()
	d := domain.Doc{Kind: domain.KindPuskesmas, Reference: "Surat 1", Date: "2025-11-02", Until: "2026-12-20", Note: "renew"}
	if err := st.SaveDoc(ctx, a, u, d); err != nil {
		t.Fatal(err)
	}
	d.Reference = "Surat 2"
	if err := st.SaveDoc(ctx, a, u, d); err != nil {
		t.Fatal(err)
	}
	docs, err := st.Docs(ctx, a)
	if err != nil || len(docs) != 1 || docs[0].Reference != "Surat 2" || docs[0].Until != "2026-12-20" {
		t.Fatalf("docs: %+v err=%v", docs, err)
	}
	if other, _ := st.Docs(ctx, b); len(other) != 0 {
		t.Fatal("facility B sees facility A's papers")
	}
	if err := st.DeleteDoc(ctx, b, domain.KindPuskesmas); err != nil {
		t.Fatal(err)
	}
	if docs, _ := st.Docs(ctx, a); len(docs) != 1 {
		t.Fatal("facility B deleted facility A's paper")
	}
	if err := st.DeleteDoc(ctx, a, domain.KindPuskesmas); err != nil {
		t.Fatal(err)
	}
	if docs, _ := st.Docs(ctx, a); len(docs) != 0 {
		t.Fatal("delete did not remove the paper")
	}
}
