package service_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/auth/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// signer registers a doctor of fac-1 and returns the principal of the session that is in the facility.
func (r *rig) signer(t *testing.T, email string) authctx.Principal {
	t.Helper()
	ctx := context.Background()
	pair := register(t, r.svc, email)
	p, _ := r.svc.VerifyAccessToken(pair.AccessToken)
	r.st.AddMembership(p.UserID, "fac-1", domain.RoleDoctor)
	scoped, err := r.svc.SwitchFacility(ctx, p.UserID, pair.RefreshToken, "fac-1")
	if err != nil {
		t.Fatal(err)
	}
	p, err = r.svc.VerifyAccessToken(scoped.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSessions_ListRevokeOthers(t *testing.T) {
	r := newRig(t)
	ctx := domain.WithClient(context.Background(), domain.ClientInfo{IP: "1.2.3.4", DeviceName: "Pixel 8", Platform: "android"})
	p := r.signer(t, "dr@example.com")
	// A second device signs in.
	if _, err := r.svc.Login(domain.WithClient(context.Background(), domain.ClientInfo{IP: "5.6.7.8",
		UserAgent: "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605 Chrome/120.0 Safari/537"}), "dr@example.com", "correct-horse"); err != nil {
		t.Fatal(err)
	}
	_ = ctx
	list, err := r.svc.Sessions(context.Background(), p)
	if err != nil || len(list) != 2 {
		t.Fatalf("sessions: %v %+v", err, list)
	}
	var cur, web int
	for _, s := range list {
		if s.Current {
			cur++
			if s.ID != p.SessionID {
				t.Fatal("current session is not the caller's")
			}
		}
		if s.Platform == "web" && s.DeviceName == "Mac · Chrome" {
			web++
		}
	}
	if cur != 1 || web != 1 {
		t.Fatalf("current=%d web=%d in %+v", cur, web, list)
	}

	n, err := r.svc.RevokeOtherSessions(context.Background(), p)
	if err != nil || n != 1 {
		t.Fatalf("revoke others: %v %d", err, n)
	}
	if list, _ := r.svc.Sessions(context.Background(), p); len(list) != 1 || !list[0].Current {
		t.Fatalf("after revoke others: %+v", list)
	}
	// A token without a session id cannot say which one to keep.
	if _, err := r.svc.RevokeOtherSessions(context.Background(), authctx.Principal{UserID: p.UserID}); !errors.Is(err, domain.ErrInvalidToken) {
		t.Fatalf("legacy token: %v", err)
	}
}

func TestSessions_RevokeOwnOnly(t *testing.T) {
	r := newRig(t)
	a, b := r.signer(t, "a@example.com"), r.signer(t, "b@example.com")
	if err := r.svc.RevokeSession(context.Background(), a, b.SessionID); !errors.Is(err, domain.ErrSessionNotFound) {
		t.Fatalf("foreign session: %v", err)
	}
	if err := r.svc.RevokeSession(context.Background(), a, "not-a-uuid"); !errors.Is(err, domain.ErrSessionNotFound) {
		t.Fatalf("bad id: %v", err)
	}
	if err := r.svc.RevokeSession(context.Background(), a, a.SessionID); err != nil {
		t.Fatal(err)
	}
	if err := r.svc.RevokeSession(context.Background(), a, a.SessionID); !errors.Is(err, domain.ErrSessionNotFound) {
		t.Fatalf("second revoke: %v", err)
	}
}

func TestSecurity_Settings(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	p := r.signer(t, "dr@example.com")
	st, err := r.svc.Security(ctx, p)
	if err != nil || st.AutoLockMinutes != 15 || !st.PinOnLabReview || !st.FailedSigninAlert || st.SMSBackup || st.SigningPinSet {
		t.Fatalf("defaults: %v %+v", err, st)
	}
	if _, err := r.svc.Security(ctx, authctx.Principal{UserID: p.UserID}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("patient context: %v", err)
	}
	prefs := domain.SecurityPrefs{AutoLockMinutes: 7}
	var ve *domain.ValidationError
	if _, err := r.svc.UpdateSecurity(ctx, p, prefs); !errors.As(err, &ve) || ve.Fields["auto_lock_minutes"] == "" {
		t.Fatalf("bad auto lock: %v", err)
	}
	prefs = domain.SecurityPrefs{AutoLockMinutes: 30, SMSBackup: true}
	if _, err := r.svc.UpdateSecurity(ctx, p, prefs); !errors.As(err, &ve) || ve.Code != "phone_not_verified" {
		t.Fatalf("sms backup without phone: %v", err)
	}
	prefs.SMSBackup = false
	got, err := r.svc.UpdateSecurity(ctx, p, prefs)
	if err != nil || got.AutoLockMinutes != 30 || got.PinOnLabReview || got.FailedSigninAlert {
		t.Fatalf("saved: %v %+v", err, got)
	}
}

func TestSigningPin_Format(t *testing.T) {
	r := newRig(t)
	p := r.signer(t, "dr@example.com")
	for _, pin := range []string{"12345", "1234567", "abcdef", "111111", "123456", "654321", "121212", "123123", "012345"} {
		var ve *domain.ValidationError
		if err := r.svc.SetSigningPin(context.Background(), p, pin, "correct-horse"); !errors.As(err, &ve) || ve.Code != "invalid_pin" {
			t.Errorf("pin %q: want invalid_pin, got %v", pin, err)
		}
	}
	if err := r.svc.SetSigningPin(context.Background(), p, "482915", "correct-horse"); err != nil {
		t.Fatal(err)
	}
}

func TestSigningPin_RoleAndPassword(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	p := r.signer(t, "dr@example.com")
	if err := r.svc.SetSigningPin(ctx, p, "482915", "wrong-password"); !errors.Is(err, domain.ErrWrongPassword) {
		t.Fatalf("wrong password: %v", err)
	}
	admin := r.signer(t, "admin@example.com")
	admin.Role = domain.RoleAdmin
	if err := r.svc.SetSigningPin(ctx, admin, "482915", "correct-horse"); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("admin: %v", err)
	}
	if err := r.svc.SetSigningPin(ctx, admin, "482915", "correct-horse"); !errors.Is(err, domain.ErrSigningRoleRequired) {
		t.Fatalf("admin code: %v", err)
	}
	if _, _, err := r.svc.VerifySigningPinFor(ctx, admin, "482915"); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("admin verify: %v", err)
	}
}

func TestSigningPin_VerifyTokenAndLockout(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	p := r.signer(t, "dr@example.com")
	if _, _, err := r.svc.VerifySigningPinFor(ctx, p, "482915"); !errors.Is(err, domain.ErrSigningPinNotSet) {
		t.Fatalf("no pin: %v", err)
	}
	if err := r.svc.SetSigningPin(ctx, p, "482915", "correct-horse"); err != nil {
		t.Fatal(err)
	}
	tok, ttl, err := r.svc.VerifySigningPinFor(ctx, p, "482915")
	if err != nil || ttl != 120 || len(tok) < 20 || tok[:4] != "sgn_" {
		t.Fatalf("verify: %v %d %q", err, ttl, tok)
	}
	// Single use, bound to the user.
	other := r.signer(t, "other@example.com")
	if err := r.svc.ConsumeSigningToken(ctx, other.UserID, tok); !errors.Is(err, domain.ErrInvalidPin) {
		t.Fatalf("other user's token: %v", err)
	}
	if err := r.svc.AuthorizeSigning(ctx, p.UserID, "", tok); err != nil {
		t.Fatalf("first use: %v", err)
	}
	if err := r.svc.AuthorizeSigning(ctx, p.UserID, "", tok); !errors.Is(err, domain.ErrInvalidPin) {
		t.Fatalf("reuse: %v", err)
	}
	// Expiry.
	tok, _, _ = r.svc.VerifySigningPinFor(ctx, p, "482915")
	r.clk.advance(domain.SigningTokenTTL + time.Second)
	if err := r.svc.ConsumeSigningToken(ctx, p.UserID, tok); !errors.Is(err, domain.ErrInvalidPin) {
		t.Fatalf("expired: %v", err)
	}

	// Five wrong PINs, then the lock holds even for the right one.
	for i := 0; i < domain.PinMaxFailures; i++ {
		if err := r.svc.VerifySigningPin(ctx, p.UserID, "000001"); !errors.Is(err, domain.ErrInvalidPin) {
			t.Fatalf("wrong #%d: %v", i, err)
		}
	}
	var locked *domain.SigningLockedError
	if err := r.svc.VerifySigningPin(ctx, p.UserID, "482915"); !errors.As(err, &locked) || locked.RetryAfter <= 0 {
		t.Fatalf("locked: %v", err)
	}
	r.clk.advance(domain.PinLockDuration + time.Second)
	if err := r.svc.VerifySigningPin(ctx, p.UserID, "482915"); err != nil {
		t.Fatalf("after lock: %v", err)
	}
}

func TestSigningPin_ChangeInvalidatesTokens(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	p := r.signer(t, "dr@example.com")
	_ = r.svc.SetSigningPin(ctx, p, "482915", "correct-horse")
	tok, _, _ := r.svc.VerifySigningPinFor(ctx, p, "482915")
	if err := r.svc.SetSigningPin(ctx, p, "739204", "correct-horse"); err != nil {
		t.Fatal(err)
	}
	if err := r.svc.ConsumeSigningToken(ctx, p.UserID, tok); !errors.Is(err, domain.ErrInvalidPin) {
		t.Fatalf("token after change: %v", err)
	}
	if err := r.svc.VerifySigningPin(ctx, p.UserID, "482915"); !errors.Is(err, domain.ErrInvalidPin) {
		t.Fatalf("old pin: %v", err)
	}
}

func TestActivity(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	p := r.signer(t, "dr@example.com")
	bad := domain.WithClient(ctx, domain.ClientInfo{IP: "9.9.9.9", UserAgent: "Mozilla/5.0 (Windows NT 10.0) Firefox/121.0"})
	_, _ = r.svc.Login(bad, "dr@example.com", "nope-nope-nope")
	_ = r.svc.SetSigningPin(ctx, p, "482915", "correct-horse")

	a, err := r.svc.Activity(ctx, p, 0, nil)
	if err != nil || len(a.Events) < 2 {
		t.Fatalf("activity: %v %+v", err, a)
	}
	if a.Events[0].Kind != domain.EventSigningPinChanged {
		t.Fatalf("newest first, got %s", a.Events[0].Kind)
	}
	if a.LatestFailed == nil || a.LatestFailed.OK || a.LatestFailed.DeviceName != "Windows · Firefox" {
		t.Fatalf("alert: %+v", a.LatestFailed)
	}
	// Paging.
	page, err := r.svc.Activity(ctx, p, 1, nil)
	if err != nil || len(page.Events) != 1 || page.Next == nil {
		t.Fatalf("page: %v %+v", err, page)
	}
	next, _ := r.svc.Activity(ctx, p, 1, page.Next)
	if len(next.Events) != 1 || next.Events[0].ID == page.Events[0].ID {
		t.Fatalf("page 2: %+v", next)
	}
	// Alert off and out of range.
	_, _ = r.svc.UpdateSecurity(ctx, p, domain.SecurityPrefs{AutoLockMinutes: 15})
	if a, _ := r.svc.Activity(ctx, p, 10, nil); a.LatestFailed != nil {
		t.Fatal("alert shown while switched off")
	}
	var ve *domain.ValidationError
	if _, err := r.svc.Activity(ctx, p, 51, nil); !errors.As(err, &ve) {
		t.Fatalf("limit 51: %v", err)
	}
	// Alert expires after 7 days.
	_, _ = r.svc.UpdateSecurity(ctx, p, domain.SecurityPrefs{AutoLockMinutes: 15, FailedSigninAlert: true})
	r.clk.advance(8 * 24 * time.Hour)
	if a, _ := r.svc.Activity(ctx, p, 10, nil); a.LatestFailed != nil {
		t.Fatal("stale alert shown")
	}
}
