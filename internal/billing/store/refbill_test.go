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

	"github.com/sangmul/medikmu-backend/internal/billing/domain"
	"github.com/sangmul/medikmu-backend/internal/billing/store"
	"github.com/sangmul/medikmu-backend/internal/platform/dbtest"
)

func newStore(t *testing.T) (*store.Postgres, *pgxpool.Pool, string, string) {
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
	cfg, _ := pgxpool.ParseConfig(url)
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
	var fac, doc string
	if err := pool.QueryRow(ctx, `INSERT INTO facilities (name, kind) VALUES ('Klinik', 'clinic') RETURNING id`).Scan(&fac); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (email, password_hash, full_name) VALUES ('dr@example.test', 'x', 'dr. Rina') RETURNING id`).Scan(&doc); err != nil {
		t.Fatal(err)
	}
	return store.New(pool), pool, fac, doc
}

// A bill can be for an admission that is not an appointment, and for a patient who is not registered.
func TestBillForAnAdmissionWithoutRegisteredPatient(t *testing.T) {
	st, _, fac, doc := newStore(t)
	ctx := context.Background()
	ref := "0192b200-0000-7000-8000-000000000001"
	b, created, err := st.Open(ctx, fac, domain.NewBill{VisitID: ref, RefType: domain.RefAdmission, PatientName: "Walk-in", AgeLabel: "4 yr", DoctorID: doc, DoctorName: "dr. Rina", Date: "2026-10-21", BPJS: false})
	if err != nil || !created || b.RefType != domain.RefAdmission || b.PatientID != "" || b.VisitID != ref {
		t.Fatalf("open = %+v created=%v err=%v", b, created, err)
	}
	again, created, err := st.Open(ctx, fac, domain.NewBill{VisitID: ref, RefType: domain.RefAdmission, PatientName: "Walk-in", DoctorID: doc, DoctorName: "dr. Rina", Date: "2026-10-21"})
	if err != nil || created || again.ID != b.ID {
		t.Fatalf("a second open returns the same bill: %+v created=%v err=%v", again, created, err)
	}
	line := domain.Line{Kind: "other", Label: "Room and nursing care, day 1", Amount: 350000, Date: "2026-10-21", SourceModule: "inpatient", SourceID: "room-day:1"}
	if out, err := st.AddLine(ctx, fac, b.ID, line); err != nil || len(out.Lines) != 1 {
		t.Fatalf("add line = %+v err=%v", out, err)
	}
	if out, err := st.AddLine(ctx, fac, b.ID, line); err != nil || len(out.Lines) != 1 {
		t.Fatalf("a repeat of the same source adds nothing: %+v err=%v", out, err)
	}
	if _, err := st.ByVisit(ctx, "0192a000-0000-7000-8000-0000000000ff", ref); !errors.Is(err, domain.ErrBillNotFound) {
		t.Fatalf("another facility: %v", err)
	}
	// An old-style visit bill still reads as a visit.
	if got, _ := st.Get(ctx, fac, b.ID); got.RefType != domain.RefAdmission {
		t.Fatalf("ref type = %q", got.RefType)
	}
}
