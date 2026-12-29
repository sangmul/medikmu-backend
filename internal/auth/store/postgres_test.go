package store_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/auth/domain"
	"github.com/sangmul/medikmu-backend/internal/auth/store"
	"github.com/sangmul/medikmu-backend/internal/platform/dbtest"
)

// newStore runs against a real Postgres (TEST_DATABASE_URL), in a throwaway schema with all
// migrations applied. Skipped when the variable is not set.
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

func TestUsers(t *testing.T) {
	st, _ := newStore(t)
	ctx := context.Background()

	u, err := st.CreateUser(ctx, domain.User{Email: "budi@example.com", Phone: "0812", PasswordHash: "h", FullName: "Budi"})
	if err != nil || u.ID == "" {
		t.Fatalf("create: %v %+v", err, u)
	}
	if _, err := st.CreateUser(ctx, domain.User{Email: "budi@example.com", PasswordHash: "h", FullName: "X"}); !errors.Is(err, domain.ErrEmailTaken) {
		t.Fatalf("dup email: want ErrEmailTaken, got %v", err)
	}
	if _, err := st.CreateUser(ctx, domain.User{Email: "lain@example.com", Phone: "0812", PasswordHash: "h", FullName: "X"}); !errors.Is(err, domain.ErrPhoneTaken) {
		t.Fatalf("dup phone: want ErrPhoneTaken, got %v", err)
	}
	// Two users without a phone must not collide.
	for _, e := range []string{"a@example.com", "b@example.com"} {
		if _, err := st.CreateUser(ctx, domain.User{Email: e, PasswordHash: "h", FullName: "N"}); err != nil {
			t.Fatalf("phoneless user %s: %v", e, err)
		}
	}

	got, err := st.UserByEmail(ctx, "budi@example.com")
	if err != nil || got.ID != u.ID || got.Phone != "0812" {
		t.Fatalf("by email: %v %+v", err, got)
	}
	if _, err := st.UserByID(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UserByEmail(ctx, "nobody@example.com"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}

func TestUpdateProfile(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	a, _ := st.CreateUser(ctx, domain.User{Email: "a@example.com", PasswordHash: "h", FullName: "A"})
	b, _ := st.CreateUser(ctx, domain.User{Email: "b@example.com", PasswordHash: "h", FullName: "B"})

	got, err := st.UpdateProfile(ctx, a.ID, "Budi", "0812")
	if err != nil || got.FullName != "Budi" || got.Phone != "0812" || got.PhoneVerified {
		t.Fatalf("update: %v %+v", err, got)
	}
	if _, err := st.UpdateProfile(ctx, b.ID, "Siti", "0812"); !errors.Is(err, domain.ErrPhoneTaken) {
		t.Fatalf("duplicate phone: want ErrPhoneTaken, got %v", err)
	}
	// Clearing the phone frees it, and two accounts without a phone do not collide.
	if got, err := st.UpdateProfile(ctx, a.ID, "Budi", ""); err != nil || got.Phone != "" {
		t.Fatalf("clear: %v %+v", err, got)
	}
	if _, err := st.UpdateProfile(ctx, b.ID, "Siti", "0812"); err != nil {
		t.Fatalf("phone should be free after it was cleared: %v", err)
	}
	if _, err := st.UpdateProfile(ctx, "00000000-0000-4000-8000-000000000000", "X", ""); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("unknown user: want ErrNotFound, got %v", err)
	}

	// Verification belongs to a specific number: it survives a no-op save and resets when the number changes.
	if _, err := pool.Exec(ctx, `UPDATE users SET phone_verified_at = now() WHERE id = $1`, b.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.UpdateProfile(ctx, b.ID, "Siti Baru", "0812"); !got.PhoneVerified {
		t.Fatal("saving the same number must keep it verified")
	}
	if got, _ := st.UpdateProfile(ctx, b.ID, "Siti Baru", "0899"); got.PhoneVerified {
		t.Fatal("changing the number must reset verification")
	}
}

func TestMemberships(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	u, _ := st.CreateUser(ctx, domain.User{Email: "dokter@example.com", PasswordHash: "h", FullName: "Dr"})

	var facilityID string
	if err := pool.QueryRow(ctx, `INSERT INTO facilities (name, kind) VALUES ('Klinik A', 'clinic') RETURNING id`).Scan(&facilityID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, 'doctor')`, u.ID, facilityID); err != nil {
		t.Fatal(err)
	}
	ms, err := st.Memberships(ctx, u.ID)
	if err != nil || len(ms) != 1 || ms[0].FacilityID != facilityID || ms[0].Role != "doctor" {
		t.Fatalf("memberships: %v %+v", err, ms)
	}
	if none, err := st.Memberships(ctx, "00000000-0000-0000-0000-000000000000"); err != nil || len(none) != 0 {
		t.Fatalf("unknown user: %v %+v", err, none)
	}
}

func TestRefreshTokens(t *testing.T) {
	st, _ := newStore(t)
	ctx := context.Background()
	u, _ := st.CreateUser(ctx, domain.User{Email: "budi@example.com", PasswordHash: "h", FullName: "Budi"})
	family := "11111111-1111-4111-8111-111111111111"

	for _, h := range []string{"hash-1", "hash-2"} {
		if err := st.InsertRefreshToken(ctx, domain.RefreshToken{
			UserID: u.ID, FamilyID: family, TokenHash: h, ExpiresAt: time.Now().Add(time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
	}
	tok, err := st.RefreshTokenByHash(ctx, "hash-1")
	if err != nil || tok.UsedAt != nil || tok.RevokedAt != nil || tok.FacilityID != "" {
		t.Fatalf("lookup: %v %+v", err, tok)
	}
	if _, err := st.RefreshTokenByHash(ctx, "nope"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}

	// Atomic: of 10 concurrent attempts on one token exactly one wins.
	var wins atomic.Int32
	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ok, err := st.MarkRefreshTokenUsed(ctx, tok.ID, time.Now()); err == nil && ok {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("want exactly 1 winner, got %d", wins.Load())
	}

	if err := st.RevokeFamily(ctx, family, time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{"hash-1", "hash-2"} {
		if got, _ := st.RefreshTokenByHash(ctx, h); got.RevokedAt == nil {
			t.Fatalf("%s should be revoked", h)
		}
	}
}

func TestOTPLifecycle(t *testing.T) {
	st, _ := newStore(t)
	ctx := context.Background()
	u, _ := st.CreateUser(ctx, domain.User{Email: "a@example.com", PasswordHash: "h", FullName: "A"})
	now := time.Now().UTC()

	first, err := st.CreateOTP(ctx, domain.OTP{UserID: u.ID, Purpose: domain.PurposePasswordReset, Target: "a@example.com", CodeHash: "h1", ExpiresAt: now.Add(10 * time.Minute)}, now)
	if err != nil {
		t.Fatal(err)
	}
	// a new code for the same (purpose, target) invalidates the old one
	second, err := st.CreateOTP(ctx, domain.OTP{UserID: u.ID, Purpose: domain.PurposePasswordReset, Target: "a@example.com", CodeHash: "h2", ExpiresAt: now.Add(10 * time.Minute)}, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	got, err := st.ActiveOTPByTarget(ctx, domain.PurposePasswordReset, "a@example.com")
	if err != nil || got.ID != second.ID || got.CodeHash != "h2" {
		t.Fatalf("active: %v %+v", err, got)
	}
	if ok, _ := st.ConsumeOTP(ctx, first.ID, now); ok {
		t.Fatal("the invalidated code must not be consumable")
	}
	n, err := st.CountOTPsSince(ctx, domain.PurposePasswordReset, "a@example.com", now.Add(-time.Hour))
	if err != nil || n != 2 {
		t.Fatalf("count includes consumed rows: %v %d", err, n)
	}
	if last, _ := st.LastOTPAt(ctx, domain.PurposePasswordReset, "a@example.com"); last.IsZero() {
		t.Fatal("last otp time missing")
	}

	// attempts are atomic counters
	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = st.AddOTPAttempt(ctx, second.ID) }()
	}
	wg.Wait()
	if got, _ := st.ActiveOTPByTarget(ctx, domain.PurposePasswordReset, "a@example.com"); got.Attempts != 5 {
		t.Fatalf("attempts: %d", got.Attempts)
	}

	// of concurrent consumes exactly one wins
	var wins atomic.Int32
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ok, err := st.ConsumeOTP(ctx, second.ID, now); err == nil && ok {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("want 1 winner, got %d", wins.Load())
	}
	if _, err := st.ActiveOTPByTarget(ctx, domain.PurposePasswordReset, "a@example.com"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("consumed code must not be active: %v", err)
	}

	// user-bound purposes: a new request replaces the old one even for a different target
	if _, err := st.CreateOTP(ctx, domain.OTP{UserID: u.ID, Purpose: domain.PurposeEmailChange, Target: "x@example.com", CodeHash: "c1", ExpiresAt: now.Add(time.Hour)}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateOTP(ctx, domain.OTP{UserID: u.ID, Purpose: domain.PurposeEmailChange, Target: "y@example.com", CodeHash: "c2", ExpiresAt: now.Add(time.Hour)}, now); err != nil {
		t.Fatal(err)
	}
	if o, err := st.ActiveOTPByUser(ctx, u.ID, domain.PurposeEmailChange); err != nil || o.Target != "y@example.com" {
		t.Fatalf("by user: %v %+v", err, o)
	}
}

func TestLoginThrottleBackoffMatchesDomain(t *testing.T) {
	st, _ := newStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	for i := 1; i <= 8; i++ {
		until, err := st.RecordLoginFailure(ctx, "key", now)
		if err != nil {
			t.Fatal(err)
		}
		want := domain.LockDuration(i)
		if want == 0 {
			if !until.IsZero() {
				t.Fatalf("failure %d must not lock", i)
			}
			continue
		}
		if got := until.Sub(now); got != want {
			t.Fatalf("failure %d: lock %v, want %v", i, got, want)
		}
	}
	if until, _ := st.Throttle(ctx, "key"); until.IsZero() {
		t.Fatal("throttle lost")
	}
	if until, _ := st.Throttle(ctx, "other"); !until.IsZero() {
		t.Fatal("keys must be independent")
	}
	if err := st.ResetThrottle(ctx, "key"); err != nil {
		t.Fatal(err)
	}
	if until, _ := st.Throttle(ctx, "key"); !until.IsZero() {
		t.Fatal("reset failed")
	}
}

func TestSessionsPasswordEmailAndEvents(t *testing.T) {
	st, _ := newStore(t)
	ctx := context.Background()
	u, _ := st.CreateUser(ctx, domain.User{Email: "a@example.com", PasswordHash: "h", FullName: "A"})
	other, _ := st.CreateUser(ctx, domain.User{Email: "b@example.com", PasswordHash: "h", FullName: "B"})
	famA, famB, famOther := "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222", "33333333-3333-4333-8333-333333333333"
	for i, f := range []struct{ user, fam string }{{u.ID, famA}, {u.ID, famB}, {other.ID, famOther}} {
		if err := st.InsertRefreshToken(ctx, domain.RefreshToken{UserID: f.user, FamilyID: f.fam, TokenHash: fmt.Sprintf("h%d", i), ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.RevokeUserSessions(ctx, u.ID, famA, time.Now()); err != nil {
		t.Fatal(err)
	}
	for hash, revoked := range map[string]bool{"h0": false, "h1": true, "h2": false} {
		tok, _ := st.RefreshTokenByHash(ctx, hash)
		if (tok.RevokedAt != nil) != revoked {
			t.Errorf("%s revoked=%v, want %v", hash, tok.RevokedAt != nil, revoked)
		}
	}
	if err := st.RevokeUserSessions(ctx, u.ID, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	if tok, _ := st.RefreshTokenByHash(ctx, "h0"); tok.RevokedAt == nil {
		t.Error("empty exception must revoke every session")
	}

	if err := st.SetPassword(ctx, u.ID, "new-hash"); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.UserByID(ctx, u.ID); got.PasswordHash != "new-hash" || got.EmailVerified {
		t.Fatalf("password/verified: %+v", got)
	}
	if err := st.MarkEmailVerified(ctx, u.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.UserByID(ctx, u.ID); !got.EmailVerified {
		t.Fatal("verified flag")
	}
	if err := st.ChangeEmail(ctx, u.ID, "b@example.com", time.Now()); !errors.Is(err, domain.ErrEmailTaken) {
		t.Fatalf("taken: %v", err)
	}
	if err := st.ChangeEmail(ctx, u.ID, "new@example.com", time.Now()); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.UserByEmail(ctx, "new@example.com"); got.ID != u.ID || !got.EmailVerified {
		t.Fatalf("after change: %+v", got)
	}
	if err := st.SetPassword(ctx, "00000000-0000-0000-0000-000000000000", "x"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("unknown user: %v", err)
	}

	// events: known user and unknown e-mail (no user id)
	for _, e := range []domain.AuthEvent{
		{UserID: u.ID, EmailHash: "eh", Kind: domain.EventSignIn, IP: "203.0.113.1", UserAgent: "ua", At: time.Now()},
		{EmailHash: "unknown-hash", Kind: domain.EventSignInFailed, At: time.Now()},
	} {
		if err := st.InsertAuthEvent(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
}
