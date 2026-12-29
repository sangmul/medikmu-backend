package store_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/auth/domain"
)

func TestTOTPLifecycle(t *testing.T) {
	st, pool := newStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	u, _ := st.CreateUser(ctx, domain.User{Email: "a@example.com", PasswordHash: "h", FullName: "A"})

	if _, err := st.TOTP(ctx, u.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("none yet: %v", err)
	}
	if ok, err := st.EnableTOTP(ctx, u.ID, 5, []string{"x"}, now); err != nil || ok {
		t.Fatalf("enable without setup: %v %v", err, ok)
	}
	if err := st.SaveTOTPSetup(ctx, u.ID, []byte("sealed-1"), now); err != nil {
		t.Fatal(err)
	}
	// A new setup replaces a pending one.
	if err := st.SaveTOTPSetup(ctx, u.ID, []byte("sealed-2"), now); err != nil {
		t.Fatal(err)
	}
	rec, err := st.TOTP(ctx, u.ID)
	if err != nil || string(rec.Secret) != "sealed-2" || !rec.Pending || rec.EnabledAt != nil {
		t.Fatalf("pending: %v %+v", err, rec)
	}
	if ok, _ := st.UseTOTPStep(ctx, u.ID, 9); ok {
		t.Fatal("a pending secret accepted a step")
	}
	if ok, err := st.EnableTOTP(ctx, u.ID, 100, []string{"h1", "h2", "h3"}, now); err != nil || !ok {
		t.Fatalf("enable: %v %v", err, ok)
	}
	if ok, _ := st.EnableTOTP(ctx, u.ID, 101, []string{"zz"}, now); ok {
		t.Fatal("enabled twice")
	}
	if err := st.SaveTOTPSetup(ctx, u.ID, []byte("sealed-3"), now); !errors.Is(err, domain.ErrTwoStepAlreadyEnabled) {
		t.Fatalf("setup over an active secret: %v", err)
	}
	rec, _ = st.TOTP(ctx, u.ID)
	if rec.Pending || rec.EnabledAt == nil || rec.LastUsedStep != 100 || string(rec.Secret) != "sealed-2" {
		t.Fatalf("active: %+v", rec)
	}
	if s, _ := st.Security(ctx, u.ID); !s.TwoStepEnabled {
		t.Fatal("two_step_enabled flag not set")
	}

	// Steps only move forward.
	if ok, _ := st.UseTOTPStep(ctx, u.ID, 100); ok {
		t.Fatal("replayed step accepted")
	}
	if ok, _ := st.UseTOTPStep(ctx, u.ID, 101); !ok {
		t.Fatal("next step rejected")
	}
	if ok, _ := st.UseTOTPStep(ctx, u.ID, 101); ok {
		t.Fatal("step used twice")
	}

	// Backup codes: single use, replaced as a set.
	if n, _ := st.BackupCodesRemaining(ctx, u.ID); n != 3 {
		t.Fatalf("remaining: %d", n)
	}
	if ok, _ := st.ConsumeBackupCode(ctx, u.ID, "h1"); !ok {
		t.Fatal("first use failed")
	}
	if ok, _ := st.ConsumeBackupCode(ctx, u.ID, "h1"); ok {
		t.Fatal("code reused")
	}
	if ok, _ := st.ConsumeBackupCode(ctx, "00000000-0000-4000-8000-000000000000", "h2"); ok {
		t.Fatal("another user's code accepted")
	}
	if err := st.ReplaceBackupCodes(ctx, u.ID, []string{"n1", "n2"}); err != nil {
		t.Fatal(err)
	}
	if n, _ := st.BackupCodesRemaining(ctx, u.ID); n != 2 {
		t.Fatalf("after replace: %d", n)
	}
	if ok, _ := st.ConsumeBackupCode(ctx, u.ID, "h2"); ok {
		t.Fatal("old code survived replacement")
	}

	// Disable wipes everything tied to the authenticator.
	if err := st.CreateTrustedDevice(ctx, u.ID, "dev", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := st.DisableTOTP(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.TOTP(ctx, u.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("after disable: %v", err)
	}
	if ok, _ := st.IsTrustedDevice(ctx, u.ID, "dev", now); ok {
		t.Fatal("trusted device survived disable")
	}
	if n, _ := st.BackupCodesRemaining(ctx, u.ID); n != 0 {
		t.Fatalf("codes survived disable: %d", n)
	}
	if s, _ := st.Security(ctx, u.ID); s.TwoStepEnabled {
		t.Fatal("flag still set")
	}
	var plain int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM user_totp WHERE secret_encrypted = 'sealed-2'`).Scan(&plain); err != nil || plain != 0 {
		t.Fatalf("secret row survived: %v %d", err, plain)
	}
}

func TestChallengesAndTrustedDevices(t *testing.T) {
	st, _ := newStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	u, _ := st.CreateUser(ctx, domain.User{Email: "a@example.com", PasswordHash: "h", FullName: "A"})

	if err := st.CreateChallenge(ctx, u.ID, "c1", now.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	ch, err := st.ChallengeByHash(ctx, "c1", now)
	if err != nil || ch.UserID != u.ID || ch.Attempts != 0 {
		t.Fatalf("challenge: %v %+v", err, ch)
	}
	if _, err := st.ChallengeByHash(ctx, "c1", now.Add(6*time.Minute)); !errors.Is(err, domain.ErrChallengeExpired) {
		t.Fatalf("expired: %v", err)
	}
	if _, err := st.ChallengeByHash(ctx, "nope", now); !errors.Is(err, domain.ErrChallengeExpired) {
		t.Fatalf("unknown: %v", err)
	}
	if n, err := st.AddChallengeAttempt(ctx, "c1"); err != nil || n != 1 {
		t.Fatalf("attempt: %v %d", err, n)
	}

	// Exactly one of many parallel consumers wins.
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ok, err := st.ConsumeChallenge(ctx, "c1", now); err != nil {
				t.Error(err)
			} else if ok {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("challenge consumed %d times", wins)
	}
	if _, err := st.ChallengeByHash(ctx, "c1", now); !errors.Is(err, domain.ErrChallengeExpired) {
		t.Fatalf("used challenge still live: %v", err)
	}

	if err := st.CreateTrustedDevice(ctx, u.ID, "d1", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateTrustedDevice(ctx, u.ID, "d2", now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		user, hash string
		want       bool
	}{{u.ID, "d1", true}, {u.ID, "d2", false}, {u.ID, "d3", false}, {"00000000-0000-4000-8000-000000000000", "d1", false}} {
		if got, _ := st.IsTrustedDevice(ctx, c.user, c.hash, now); got != c.want {
			t.Errorf("device %s for %s: got %v want %v", c.hash, c.user, got, c.want)
		}
	}
	if n, err := st.PurgeTwoFactor(ctx, now); err != nil || n != 1 {
		t.Fatalf("purge: %v %d", err, n)
	}
}
