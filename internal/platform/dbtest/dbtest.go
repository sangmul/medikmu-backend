// Package dbtest has helpers for tests that share one Postgres database.
//
// Test packages run as separate processes, in parallel, against the same TEST_DATABASE_URL. Each test builds its own
// schema, and migration 000020 runs CREATE EXTENSION pg_trgm into it (and dropping the schema drops the extension again).
// Creating and dropping extensions in parallel races in the catalogs ("operator class ... concurrently dropped"), so
// tests take Lock (which also installs the extensions the migrations use once into public) around applying migrations and around dropping the schema. It is for tests only: production applies
// migrations once, from one process.
package dbtest

import (
	"context"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
)

// lockKey is an arbitrary constant shared by every test process ("MEDIKMUT").
const lockKey int64 = 0x4d4544494b4d5554

// Lock takes a Postgres advisory lock on its own connection and returns the function that releases it. The lock is also
// released when the test ends (or its process dies, as the connection closes), so a failing test cannot block the others.
func Lock(ctx context.Context, t testing.TB, url string) (unlock func()) {
	t.Helper()
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatalf("dbtest lock: connect: %v", err)
	}
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, lockKey); err != nil {
		_ = conn.Close(ctx)
		t.Fatalf("dbtest lock: %v", err)
	}
	// Extension names are global to the database but their objects live in a schema. If the first test to run a migration
	// that creates an extension installed it into its own throwaway schema, every other test would skip
	// CREATE EXTENSION IF NOT EXISTS and then fail to find its operator classes (gin_trgm_ops, btree_gist). Installing them
	// once into public (which every test's search_path ends with) fixes that, and public is never dropped.
	for _, ext := range []string{"pgcrypto", "btree_gist", "pg_trgm"} {
		if _, err := conn.Exec(ctx, `CREATE EXTENSION IF NOT EXISTS `+ext+` SCHEMA public`); err != nil {
			_ = conn.Close(ctx)
			t.Fatalf("dbtest lock: extension %s: %v", ext, err)
		}
	}
	var once sync.Once
	unlock = func() {
		once.Do(func() { _ = conn.Close(context.Background()) }) // closing the session releases the lock
	}
	t.Cleanup(unlock)
	return unlock
}
