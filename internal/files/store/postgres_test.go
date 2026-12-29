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

	"github.com/sangmul/medikmu-backend/internal/files/domain"
	"github.com/sangmul/medikmu-backend/internal/files/store"
	"github.com/sangmul/medikmu-backend/internal/platform/dbtest"
)

// newStore runs against a real Postgres (TEST_DATABASE_URL) in a throwaway schema with all migrations applied.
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

func addUser(t *testing.T, pool *pgxpool.Pool, email string) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(context.Background(),
		`INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', 'U') RETURNING id`, email).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func addFacility(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(context.Background(), `INSERT INTO facilities (name, kind) VALUES ('Klinik', 'clinic') RETURNING id`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func newFile(owner, purpose, key string) domain.File {
	return domain.File{OwnerUserID: owner, Purpose: purpose, StorageKey: key, FileName: "a.pdf", ContentType: "application/pdf",
		SizeBytes: 10, SHA256: "ab", Status: domain.StatusPending}
}

func TestInsertGetReadyAndOwnership(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	alice := addUser(t, pool, "a@example.com")

	f, err := st.Insert(ctx, newFile(alice, domain.PurposeMedicalDocument, "f/k1"))
	if err != nil || f.ID == "" || f.Status != domain.StatusPending || f.FacilityID != "" || f.AttachedToType != "" {
		t.Fatalf("insert: %v %+v", err, f)
	}
	if got, err := st.ByID(ctx, f.ID); err != nil || got.StorageKey != "f/k1" || got.OwnerUserID != alice {
		t.Fatalf("get: %v %+v", err, got)
	}
	for _, bad := range []string{"not-a-uuid", "00000000-0000-4000-8000-000000000000"} {
		if _, err := st.ByID(ctx, bad); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("%q: %v", bad, err)
		}
	}
	if ok, _ := st.MarkReady(ctx, f.ID); !ok {
		t.Fatal("pending -> ready")
	}
	if ok, _ := st.MarkReady(ctx, f.ID); ok {
		t.Fatal("ready is not pending any more")
	}
	if _, err := st.Insert(ctx, newFile(alice, "bogus", "f/k2")); err == nil {
		t.Fatal("purpose is constrained in the database")
	}
}

func TestAttachRules(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	alice, bob := addUser(t, pool, "a@example.com"), addUser(t, pool, "b@example.com")
	f, _ := st.Insert(ctx, newFile(alice, domain.PurposeChatAttachment, "f/k1"))

	if err := st.Attach(ctx, f.ID, alice, "chat_message", "m1"); !errors.Is(err, domain.ErrAlreadyAttached) {
		t.Fatalf("pending file cannot be attached: %v", err)
	}
	_, _ = st.MarkReady(ctx, f.ID)
	if err := st.Attach(ctx, f.ID, bob, "chat_message", "m1"); err == nil {
		t.Fatal("only the owner can attach")
	}
	if err := st.Attach(ctx, f.ID, alice, "chat_message", "m1"); err != nil {
		t.Fatal(err)
	}
	if err := st.Attach(ctx, f.ID, alice, "chat_message", "m2"); err == nil {
		t.Fatal("second attach must fail")
	}
	if got, _ := st.ByID(ctx, f.ID); got.AttachedToType != "chat_message" || got.AttachedToID != "m1" {
		t.Fatalf("attached: %+v", got)
	}
}

func TestAttachToFacilityAllOrNothing(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	alice, bob := addUser(t, pool, "a@example.com"), addUser(t, pool, "b@example.com")
	fac, other := addFacility(t, pool), addFacility(t, pool)
	ready := func(owner, purpose, key string) domain.File {
		f, _ := st.Insert(ctx, newFile(owner, purpose, key))
		_, _ = st.MarkReady(ctx, f.ID)
		return f
	}
	mine1 := ready(alice, domain.PurposePermitDocument, "f/m1")
	mine2 := ready(alice, domain.PurposePermitDocument, "f/m2")
	theirs := ready(bob, domain.PurposePermitDocument, "f/t1")
	logo := ready(alice, domain.PurposeFacilityLogo, "f/l1")
	pending, _ := st.Insert(ctx, newFile(alice, domain.PurposePermitDocument, "f/p1"))
	permit := domain.PurposePermitDocument

	if err := st.AttachToFacility(ctx, alice, fac, permit, []string{mine1.ID, theirs.ID}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("foreign file: %v", err)
	}
	if got, _ := st.ByID(ctx, mine1.ID); got.FacilityID != "" {
		t.Fatal("transaction must roll back")
	}
	for name, ids := range map[string][]string{"wrong purpose": {logo.ID}, "pending": {pending.ID}, "bad id": {"nope"}} {
		if err := st.AttachToFacility(ctx, alice, fac, permit, ids); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := st.CheckAttachable(ctx, alice, fac, permit, []string{mine1.ID, mine2.ID}); err != nil {
		t.Fatalf("check: %v", err)
	}
	if got, _ := st.ByID(ctx, mine1.ID); got.FacilityID != "" {
		t.Fatal("check must not write")
	}
	if err := st.AttachToFacility(ctx, alice, fac, permit, []string{mine1.ID, mine2.ID, mine1.ID}); err != nil {
		t.Fatalf("duplicate ids are fine: %v", err)
	}
	if got, _ := st.ByID(ctx, mine2.ID); got.FacilityID != fac {
		t.Fatalf("attached: %+v", got)
	}
	if err := st.AttachToFacility(ctx, alice, fac, permit, []string{mine1.ID}); err != nil {
		t.Fatalf("same facility again must be accepted: %v", err)
	}
	if err := st.AttachToFacility(ctx, alice, other, permit, []string{mine1.ID}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("another facility's file: %v", err)
	}
	if err := st.CheckAttachable(ctx, alice, other, permit, []string{mine1.ID}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("check another facility: %v", err)
	}
}

func TestStale(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	alice := addUser(t, pool, "a@example.com")
	fac := addFacility(t, pool)
	mk := func(purpose, key, status string, age time.Duration) domain.File {
		f, err := st.Insert(ctx, newFile(alice, purpose, key))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE files SET status = $2, created_at = now() - $3::interval WHERE id = $1`, f.ID, status, fmt.Sprintf("%d seconds", int(age.Seconds()))); err != nil {
			t.Fatal(err)
		}
		return f
	}
	oldPending := mk(domain.PurposeAvatar, "f/p1", "pending", 2*time.Hour)
	_ = mk(domain.PurposeAvatar, "f/p2", "pending", time.Minute)
	oldOrphan := mk(domain.PurposeMedicalDocument, "f/o1", "ready", 30*time.Hour)
	_ = mk(domain.PurposeAvatar, "f/a1", "ready", 30*time.Hour)
	attached := mk(domain.PurposeChatAttachment, "f/c1", "ready", 30*time.Hour)
	_ = st.Attach(ctx, attached.ID, alice, "chat_message", "m")
	inFacility := mk(domain.PurposePermitDocument, "f/f1", "ready", 30*time.Hour)
	_ = st.AttachToFacility(ctx, alice, fac, domain.PurposePermitDocument, []string{inFacility.ID})
	_ = mk(domain.PurposeMedicalDocument, "f/d1", "deleted", 30*time.Hour)

	got, err := st.Stale(ctx, time.Now().Add(-time.Hour), time.Now().Add(-24*time.Hour), 10)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, f := range got {
		ids[f.ID] = true
	}
	if len(got) != 2 || !ids[oldPending.ID] || !ids[oldOrphan.ID] {
		t.Fatalf("stale = %+v, want only the old pending upload and the old unattached non-avatar file", got)
	}
}
