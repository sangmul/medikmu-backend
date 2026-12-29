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

	"github.com/sangmul/medikmu-backend/internal/consent/domain"
	"github.com/sangmul/medikmu-backend/internal/consent/store"
	"github.com/sangmul/medikmu-backend/internal/platform/dbtest"
)

type env struct {
	st         *store.Postgres
	pool       *pgxpool.Pool
	facA, facB string
	patA, patB string
	user       string
}

func newEnv(t *testing.T) env {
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
	e := env{st: store.New(pool), pool: pool}
	one := func(dst *string, q string, args ...any) {
		if err := pool.QueryRow(ctx, q, args...).Scan(dst); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	one(&e.facA, `INSERT INTO facilities (name, kind) VALUES ('A', 'clinic') RETURNING id::text`)
	one(&e.facB, `INSERT INTO facilities (name, kind) VALUES ('B', 'clinic') RETURNING id::text`)
	one(&e.user, `INSERT INTO users (email, full_name, password_hash) VALUES ('n@example.test', 'Ns. Dewi', 'x') RETURNING id::text`)
	for fac, dst := range map[string]*string{e.facA: &e.patA, e.facB: &e.patB} {
		one(dst, `INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, consent_at)
			VALUES ($1, 'MRN-1', 'Rendra Wijaya', 'M', '2020-09-14', '081200000001', 'private', now()) RETURNING id::text`, fac)
	}
	return e
}

func (e env) consent(typ, until string, at time.Time) domain.Consent {
	return domain.Consent{FacilityID: e.facA, PatientID: e.patA, Type: typ, GivenBy: "Ibu Ratna", Relation: "Parent", Statement: "wording", Signature: "Ratna K",
		Witness: "Ns. Dewi", Date: at.Format("2006-01-02"), Until: until, At: at, RecordedBy: domain.Person{ID: e.user}}
}

func TestInsertListFilterAndPaging(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	base := time.Date(2026, 11, 1, 3, 0, 0, 0, time.UTC)
	var ids []string
	for i, tc := range []struct{ typ, until string }{{"treatment", ""}, {"procedure", "2026-11-10"}, {"treatment", "2026-12-31"}, {"immunization", ""}} {
		c, err := e.st.Insert(ctx, e.consent(tc.typ, tc.until, base.Add(time.Duration(i)*24*time.Hour)))
		if err != nil {
			t.Fatal(err)
		}
		if c.RecordedBy.Name != "Ns. Dewi" || c.PatientName != "Rendra Wijaya" {
			t.Fatalf("joined names: %+v", c)
		}
		ids = append(ids, c.ID)
	}
	if _, err := e.st.Withdraw(ctx, e.facA, ids[3], e.user, "changed mind", base); err != nil {
		t.Fatal(err)
	}
	today := "2026-11-20"
	list := func(f domain.Filter) []domain.Consent {
		f.Today = today
		p, err := e.st.List(ctx, e.facA, f)
		if err != nil {
			t.Fatal(err)
		}
		return p.Consents
	}
	if got := list(domain.Filter{}); len(got) != 4 || got[0].ID != ids[3] {
		t.Fatalf("newest first: %d", len(got))
	}
	if got := list(domain.Filter{Status: domain.StatusActive}); len(got) != 2 {
		t.Fatalf("active: %d", len(got))
	}
	if got := list(domain.Filter{Status: domain.StatusExpired}); len(got) != 1 || got[0].ID != ids[1] {
		t.Fatalf("expired: %d", len(got))
	}
	if got := list(domain.Filter{Status: domain.StatusWithdrawn}); len(got) != 1 || got[0].Withdrawn == nil || got[0].Withdrawn.By != "Ns. Dewi" {
		t.Fatalf("withdrawn: %+v", got)
	}
	if got := list(domain.Filter{Status: domain.StatusInactive}); len(got) != 2 {
		t.Fatalf("inactive: %d", len(got))
	}
	if got := list(domain.Filter{Type: "treatment", From: "2026-11-02"}); len(got) != 1 || got[0].ID != ids[2] {
		t.Fatalf("type+from: %d", len(got))
	}
	if got := list(domain.Filter{Query: "rend"}); len(got) != 4 {
		t.Fatalf("name query: %d", len(got))
	}
	if got := list(domain.Filter{Query: "%"}); len(got) != 0 {
		t.Fatalf("wildcards are literal: %d", len(got))
	}
	p1, _ := e.st.List(ctx, e.facA, domain.Filter{Limit: 3, Today: today})
	if len(p1.Consents) != 3 || p1.Next == "" {
		t.Fatalf("page 1: %d %q", len(p1.Consents), p1.Next)
	}
	p2, err := e.st.List(ctx, e.facA, domain.Filter{Limit: 3, Today: today, Cursor: p1.Next})
	if err != nil || len(p2.Consents) != 1 || p2.Next != "" || p2.Consents[0].ID != ids[0] {
		t.Fatalf("page 2: %+v %v", p2, err)
	}
	if _, err := e.st.List(ctx, e.facA, domain.Filter{Cursor: "garbage", Today: today}); !errors.Is(err, domain.ErrBadCursor) {
		t.Fatalf("bad cursor: %v", err)
	}
	active, err := e.st.ActiveByType(ctx, e.facA, e.patA, today)
	if err != nil || len(active) != 1 || active["treatment"].ID != ids[2] {
		t.Fatalf("active by type (latest treatment wins): %+v %v", active, err)
	}
}

func TestIsolationAndWithdraw(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	c, err := e.st.Insert(ctx, e.consent("treatment", "", time.Now().UTC()))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.ByID(ctx, e.facB, c.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("other facility by id: %v", err)
	}
	if _, err := e.st.Withdraw(ctx, e.facB, c.ID, e.user, "not yours", time.Now()); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("other facility withdraw: %v", err)
	}
	if p, _ := e.st.List(ctx, e.facB, domain.Filter{Today: "2026-01-01"}); len(p.Consents) != 0 {
		t.Fatal("other facility lists our consents")
	}
	if a, _ := e.st.ActiveByType(ctx, e.facB, e.patA, "2026-01-01"); len(a) != 0 {
		t.Fatal("other facility sees our active consents")
	}
	if _, err := e.st.Withdraw(ctx, e.facA, c.ID, e.user, "first", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.Withdraw(ctx, e.facA, c.ID, e.user, "second", time.Now()); !errors.Is(err, domain.ErrAlreadyWithdrawn) {
		t.Fatalf("second withdraw: %v", err)
	}
}

func TestRowsAreImmutable(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	c, err := e.st.Insert(ctx, e.consent("treatment", "", time.Now().UTC()))
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`UPDATE patient_consents SET statement = 'changed' WHERE id = $1`,
		`UPDATE patient_consents SET until = '2030-01-01' WHERE id = $1`,
		`UPDATE patient_consents SET signature = 'forged' WHERE id = $1`,
		`DELETE FROM patient_consents WHERE id = $1`,
	} {
		if _, err := e.pool.Exec(ctx, q, c.ID); err == nil {
			t.Errorf("%q must be rejected", q)
		}
	}
	if _, err := e.st.Withdraw(ctx, e.facA, c.ID, e.user, "ok", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE patient_consents SET withdrawn_reason = 'rewritten' WHERE id = $1`, c.ID); err == nil {
		t.Error("a withdrawal must not be rewritten")
	}
	if _, err := e.pool.Exec(ctx, `UPDATE patient_consents SET withdrawn_at = NULL, withdrawn_reason = NULL WHERE id = $1`, c.ID); err == nil {
		t.Error("a withdrawal must not be undone")
	}
}
