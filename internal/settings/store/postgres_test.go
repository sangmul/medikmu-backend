package store_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/platform/dbtest"
	"github.com/sangmul/medikmu-backend/internal/settings/domain"
	"github.com/sangmul/medikmu-backend/internal/settings/store"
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

// seed creates two users and two facilities and returns their ids.
func seed(t *testing.T, pool *pgxpool.Pool) (u1, u2, f1, f2 string) {
	t.Helper()
	ctx := context.Background()
	for i, dst := range []*string{&u1, &u2} {
		if err := pool.QueryRow(ctx, `INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'h', 'N') RETURNING id::text`,
			fmt.Sprintf("u%d@example.com", i)).Scan(dst); err != nil {
			t.Fatal(err)
		}
	}
	for i, dst := range []*string{&f1, &f2} {
		if err := pool.QueryRow(ctx, `INSERT INTO facilities (name, kind, phone, address, created_by) VALUES ($1, 'solo_doctor', '1', 'a', $2) RETURNING id::text`,
			fmt.Sprintf("F%d", i), u1).Scan(dst); err != nil {
			t.Fatal(err)
		}
	}
	return
}

func set(v string) domain.Opt { return domain.Opt{Set: true, Value: v} }

func TestPractitioner(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	u1, u2, _, _ := seed(t, pool)

	if p, err := st.Practitioner(ctx, u1); err != nil || p.Specialty != "" || p.LicenceVerifiedAt != nil {
		t.Fatalf("empty: %v %+v", err, p)
	}
	p, changed, err := st.SavePractitioner(ctx, u1, domain.ProfileUpdate{Specialty: "Pediatrics", Title: "Sp.A", Bio: "bio",
		Credentials: domain.CredentialsPatch{STRNumber: set("1234567890123456"), STRExpiry: set("2029-08-31"), STRAExpiry: set("2030-01-02")}})
	if err != nil || !changed || p.Specialty != "Pediatrics" || p.Credentials.STRExpiry != "2029-08-31" || p.Credentials.STRAExpiry != "2030-01-02" {
		t.Fatalf("save: %v %v %+v", err, changed, p)
	}
	// Partial: omitted keep, "" clears, same number is not a change, and verification survives.
	if _, err := pool.Exec(ctx, `UPDATE practitioner_credentials SET licence_verified_at = now() WHERE user_id = $1`, u1); err != nil {
		t.Fatal(err)
	}
	p, changed, err = st.SavePractitioner(ctx, u1, domain.ProfileUpdate{Specialty: "Pediatrics", Credentials: domain.CredentialsPatch{
		STRNumber: set("1234567890123456"), STRAExpiry: set(""), SIPNumber: domain.Opt{}}})
	if err != nil || changed || p.Credentials.STRExpiry != "2029-08-31" || p.Credentials.STRAExpiry != "" || p.LicenceVerifiedAt == nil || p.Title != "" {
		t.Fatalf("partial: %v %v %+v", err, changed, p)
	}
	// A changed number clears the verification.
	p, changed, err = st.SavePractitioner(ctx, u1, domain.ProfileUpdate{Specialty: "Pediatrics", Credentials: domain.CredentialsPatch{SIPNumber: set("503/1")}})
	if err != nil || !changed || p.LicenceVerifiedAt != nil || p.Credentials.SIPNumber != "503/1" {
		t.Fatalf("number change: %v %v %+v", err, changed, p)
	}
	// Persons are isolated.
	if p, _ := st.Practitioner(ctx, u2); p.Specialty != "" || p.Credentials.STRNumber != "" {
		t.Fatalf("another user's profile: %+v", p)
	}
}

func TestPractitionerPhoto(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	u1, _, f1, _ := seed(t, pool)
	var fileID string
	if err := pool.QueryRow(ctx, `INSERT INTO files (owner_user_id, facility_id, purpose, file_name, content_type, size_bytes, sha256, storage_key, status)
		VALUES ($1, $2, 'practitioner_photo', 'a.png', 'image/png', 10, repeat('a', 64), 'k1', 'ready') RETURNING id::text`, u1, f1).Scan(&fileID); err != nil {
		t.Skipf("files schema differs from the test fixture: %v", err)
	}
	p, _, err := st.SavePractitioner(ctx, u1, domain.ProfileUpdate{Specialty: "A", Photo: set(fileID)})
	if err != nil || p.PhotoFileID != fileID {
		t.Fatalf("set photo: %v %+v", err, p)
	}
	if p, _, _ = st.SavePractitioner(ctx, u1, domain.ProfileUpdate{Specialty: "A"}); p.PhotoFileID != fileID {
		t.Fatalf("photo dropped when omitted: %+v", p)
	}
	if p, _, _ = st.SavePractitioner(ctx, u1, domain.ProfileUpdate{Specialty: "A", Photo: set("")}); p.PhotoFileID != "" {
		t.Fatalf("photo not removed: %+v", p)
	}
}

func TestCallSettings(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	u1, u2, f1, f2 := seed(t, pool)
	if _, found, err := st.CallSettings(ctx, u1, f1); err != nil || found {
		t.Fatalf("none yet: %v %v", err, found)
	}
	a := domain.CallSettings{Speech: "Pasien {nama}", Screen: "s", Room: "R1", Repeat: 3, Rate: 1.25, Voice: "id"}
	if err := st.SaveCallSettings(ctx, u1, f1, a); err != nil {
		t.Fatal(err)
	}
	b := domain.CallSettings{Speech: "Lain", Repeat: 1, Rate: 0.5}
	if err := st.SaveCallSettings(ctx, u1, f2, b); err != nil {
		t.Fatal(err)
	}
	if got, found, _ := st.CallSettings(ctx, u1, f1); !found || got != a {
		t.Fatalf("f1: %v %+v", found, got)
	}
	if got, _, _ := st.CallSettings(ctx, u1, f2); got != b {
		t.Fatalf("f2: %+v", got)
	}
	if _, found, _ := st.CallSettings(ctx, u2, f1); found {
		t.Fatal("another user sees the settings")
	}
	a.Repeat = 5
	_ = st.SaveCallSettings(ctx, u1, f1, a)
	if got, _, _ := st.CallSettings(ctx, u1, f1); got.Repeat != 5 {
		t.Fatalf("update: %+v", got)
	}
	if err := st.DeleteCallSettings(ctx, u1, f1); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := st.CallSettings(ctx, u1, f1); found {
		t.Fatal("still there after delete")
	}
	if _, found, _ := st.CallSettings(ctx, u1, f2); !found {
		t.Fatal("delete touched another facility")
	}
	// The table's CHECK constraints back up the service validation.
	if err := st.SaveCallSettings(ctx, u1, f1, domain.CallSettings{Speech: "x", Repeat: 9, Rate: 1}); err == nil {
		t.Fatal("repeat 9 stored")
	}
}

func TestConnections(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	u1, u2, f1, f2 := seed(t, pool)
	t0 := time.Now().UTC().Truncate(time.Millisecond)

	c, err := st.SetConnection(ctx, f1, "", "satusehat", true, u1, t0)
	if err != nil || !c.Connected || c.ConnectedAt == nil || !c.ConnectedAt.Equal(t0) {
		t.Fatalf("connect: %v %+v", err, c)
	}
	if _, err := st.SetConnection(ctx, f1, u1, "google_calendar", true, u1, t0); err != nil {
		t.Fatal(err)
	}
	// Reconnecting keeps the first time; disconnecting clears it.
	if c, _ = st.SetConnection(ctx, f1, "", "satusehat", true, u1, t0.Add(time.Hour)); !c.ConnectedAt.Equal(t0) {
		t.Fatalf("connected_at moved: %v", c.ConnectedAt)
	}
	fac, usr, err := st.Connections(ctx, f1, u1)
	if err != nil || len(fac) != 1 || fac[0].Key != "satusehat" || len(usr) != 1 || usr[0].Key != "google_calendar" {
		t.Fatalf("connections: %v %+v %+v", err, fac, usr)
	}
	// Isolation: another facility sees no facility apps, another user sees no personal apps.
	if fac, usr, _ = st.Connections(ctx, f2, u1); len(fac) != 0 || len(usr) != 0 {
		t.Fatalf("facility leak: %+v %+v", fac, usr)
	}
	if fac, usr, _ = st.Connections(ctx, f1, u2); len(fac) != 1 || len(usr) != 0 {
		t.Fatalf("user leak: %+v %+v", fac, usr)
	}
	if c, _ = st.SetConnection(ctx, f1, "", "satusehat", false, u1, t0.Add(2*time.Hour)); c.Connected || c.ConnectedAt != nil {
		t.Fatalf("disconnect: %+v", c)
	}
	// The same app can exist once per scope: a facility row and a user row do not collide, and parallel upserts do not duplicate.
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := st.SetConnection(ctx, f2, "", "bpjs_pcare", true, u1, t0); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM integration_connections WHERE facility_id = $1 AND key = 'bpjs_pcare'`, f2).Scan(&n); err != nil || n != 1 {
		t.Fatalf("rows after parallel upserts: %v %d", err, n)
	}
}
