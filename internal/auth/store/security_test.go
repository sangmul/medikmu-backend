package store_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/auth/domain"
)

const (
	famA = "11111111-1111-4111-8111-111111111111"
	famB = "22222222-2222-4222-8222-222222222222"
	famC = "33333333-3333-4333-8333-333333333333"
)

func TestSecuritySessions(t *testing.T) {
	st, _ := newStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	u, _ := st.CreateUser(ctx, domain.User{Email: "a@example.com", PasswordHash: "h", FullName: "A"})
	o, _ := st.CreateUser(ctx, domain.User{Email: "b@example.com", PasswordHash: "h", FullName: "B"})
	for i, f := range []struct{ user, fam string }{{u.ID, famA}, {u.ID, famB}, {o.ID, famC}} {
		if err := st.InsertRefreshToken(ctx, domain.RefreshToken{UserID: f.user, FamilyID: f.fam, TokenHash: "h" + string(rune('a'+i)), ExpiresAt: now.Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
		if err := st.CreateSession(ctx, domain.Session{ID: f.fam, UserID: f.user, DeviceName: "Mac · Chrome", Platform: "web", IP: "1.1.1.1", CreatedAt: now.Add(time.Duration(i) * time.Second)}); err != nil {
			t.Fatal(err)
		}
	}
	list, err := st.ActiveSessions(ctx, u.ID, now)
	if err != nil || len(list) != 2 || list[0].ID != famB {
		t.Fatalf("active: %v %+v", err, list)
	}
	// Touch is rate limited to once a minute.
	if err := st.TouchSession(ctx, famA, now.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := st.TouchSession(ctx, famA, now.Add(2*time.Hour+10*time.Second)); err != nil {
		t.Fatal(err)
	}
	// Another user's session is not revocable.
	if ok, err := st.RevokeSession(ctx, u.ID, famC, now); err != nil || ok {
		t.Fatalf("foreign revoke: %v %v", err, ok)
	}
	if ok, err := st.RevokeSession(ctx, u.ID, famA, now); err != nil || !ok {
		t.Fatalf("revoke: %v %v", err, ok)
	}
	if ok, _ := st.RevokeSession(ctx, u.ID, famA, now); ok {
		t.Fatal("second revoke reported success")
	}
	n, err := st.RevokeOtherSessions(ctx, u.ID, famA, now)
	if err != nil || n != 1 {
		t.Fatalf("others: %v %d", err, n)
	}
	if list, _ := st.ActiveSessions(ctx, o.ID, now); len(list) != 1 {
		t.Fatalf("other user's sessions touched: %+v", list)
	}
}

func TestSecurityPrefsAndPin(t *testing.T) {
	st, _ := newStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	u, _ := st.CreateUser(ctx, domain.User{Email: "a@example.com", PasswordHash: "h", FullName: "A"})

	s, err := st.Security(ctx, u.ID)
	if err != nil || s.SecurityPrefs != domain.DefaultSecurityPrefs() || s.SigningPinSet || s.PasswordChangedAt != nil {
		t.Fatalf("defaults: %v %+v", err, s)
	}
	want := domain.SecurityPrefs{AutoLockMinutes: 0, PinOnLabReview: false, FailedSigninAlert: true}
	if err := st.SaveSecurityPrefs(ctx, u.ID, want); err != nil {
		t.Fatal(err)
	}
	if s, _ = st.Security(ctx, u.ID); s.SecurityPrefs != want {
		t.Fatalf("saved: %+v", s)
	}
	if err := st.SetPassword(ctx, u.ID, "h2"); err != nil {
		t.Fatal(err)
	}
	if s, _ = st.Security(ctx, u.ID); s.PasswordChangedAt == nil {
		t.Fatal("password_changed_at not set")
	}

	if ps, err := st.PinState(ctx, u.ID); err != nil || ps.Hash != "" {
		t.Fatalf("pin state: %v %+v", err, ps)
	}
	if err := st.SetSigningPin(ctx, u.ID, "pinhash", now); err != nil {
		t.Fatal(err)
	}
	if s, _ = st.Security(ctx, u.ID); !s.SigningPinSet {
		t.Fatal("pin not reported as set")
	}

	// Tokens: single use, expiry, bound to the user, dropped by a PIN change.
	if err := st.CreateSigningToken(ctx, u.ID, "tok1", now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if ok, _ := st.ConsumeSigningToken(ctx, "00000000-0000-4000-8000-000000000000", "tok1", now); ok {
		t.Fatal("another user consumed the token")
	}
	if ok, _ := st.ConsumeSigningToken(ctx, u.ID, "tok1", now); !ok {
		t.Fatal("first consume failed")
	}
	if ok, _ := st.ConsumeSigningToken(ctx, u.ID, "tok1", now); ok {
		t.Fatal("token reused")
	}
	_ = st.CreateSigningToken(ctx, u.ID, "tok2", now.Add(-time.Second))
	if ok, _ := st.ConsumeSigningToken(ctx, u.ID, "tok2", now); ok {
		t.Fatal("expired token accepted")
	}
	_ = st.CreateSigningToken(ctx, u.ID, "tok3", now.Add(time.Minute))
	_ = st.SetSigningPin(ctx, u.ID, "pinhash2", now)
	if ok, _ := st.ConsumeSigningToken(ctx, u.ID, "tok3", now); ok {
		t.Fatal("token survived a PIN change")
	}
}

func TestBeginPinAttemptLocksUnderConcurrency(t *testing.T) {
	st, _ := newStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	u, _ := st.CreateUser(ctx, domain.User{Email: "a@example.com", PasswordHash: "h", FullName: "A"})
	_ = st.SetSigningPin(ctx, u.ID, "pinhash", now)

	var wg sync.WaitGroup
	var mu sync.Mutex
	allowed := 0
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			until, err := st.BeginPinAttempt(ctx, u.ID, now)
			if err != nil {
				t.Error(err)
				return
			}
			if until.IsZero() {
				mu.Lock()
				allowed++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if allowed != domain.PinMaxFailures {
		t.Fatalf("parallel attempts let through: %d, want %d", allowed, domain.PinMaxFailures)
	}
	// The lock lifts after its duration, and a correct PIN clears the counter.
	later := now.Add(domain.PinLockDuration + time.Second)
	if until, _ := st.BeginPinAttempt(ctx, u.ID, later); !until.IsZero() {
		t.Fatalf("still locked: %v", until)
	}
	if err := st.ResetPinFailures(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
}

func TestAuthEventsActivityAndPurge(t *testing.T) {
	st, _ := newStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	u, _ := st.CreateUser(ctx, domain.User{Email: "a@example.com", PasswordHash: "h", FullName: "A"})
	o, _ := st.CreateUser(ctx, domain.User{Email: "b@example.com", PasswordHash: "h", FullName: "B"})
	ev := func(user, kind string, at time.Time) {
		if err := st.InsertAuthEvent(ctx, domain.AuthEvent{UserID: user, EmailHash: "x", Kind: kind, IP: "1.1.1.1", UserAgent: "ua", At: at}); err != nil {
			t.Fatal(err)
		}
	}
	ev(u.ID, domain.EventSignIn, now.Add(-3*time.Hour))
	ev(u.ID, domain.EventSignInFailed, now.Add(-2*time.Hour))
	ev(u.ID, domain.EventSigningPinChanged, now.Add(-time.Hour))
	ev(u.ID, domain.EventEmailChanged, now) // not an activity kind
	ev(o.ID, domain.EventSignIn, now)
	ev(u.ID, domain.EventSignIn, now.AddDate(-2, 0, 0)) // beyond retention

	kinds := []string{domain.EventSignIn, domain.EventSignInFailed, domain.EventSigningPinChanged}
	page, err := st.AuthEvents(ctx, u.ID, kinds, nil, 2)
	if err != nil || len(page) != 2 || page[0].Kind != domain.EventSigningPinChanged {
		t.Fatalf("page 1: %v %+v", err, page)
	}
	next, err := st.AuthEvents(ctx, u.ID, kinds, &domain.EventCursor{At: page[1].At, ID: page[1].ID}, 5)
	if err != nil || len(next) != 2 || next[0].Kind != domain.EventSignIn {
		t.Fatalf("page 2: %v %+v", err, next)
	}
	if e, err := st.LatestFailedSignIn(ctx, u.ID, now.Add(-24*time.Hour)); err != nil || e == nil || e.Kind != domain.EventSignInFailed {
		t.Fatalf("latest failed: %v %+v", err, e)
	}
	if e, _ := st.LatestFailedSignIn(ctx, u.ID, now); e != nil {
		t.Fatalf("failed before cutoff reported: %+v", e)
	}
	if n, err := st.PurgeSecurity(ctx, now.AddDate(-1, 0, 0), now); err != nil || n < 1 {
		t.Fatalf("purge: %v %d", err, n)
	}
	if all, _ := st.AuthEvents(ctx, u.ID, kinds, nil, 50); len(all) != 3 {
		t.Fatalf("after purge: %+v", all)
	}
}
