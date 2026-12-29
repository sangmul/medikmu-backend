package service_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/auth/authtest"
	"github.com/sangmul/medikmu-backend/internal/auth/domain"
	"github.com/sangmul/medikmu-backend/internal/auth/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

type notices struct{ reasons []string }

func (n *notices) SecurityChanged(_ context.Context, _, _, reason string) error {
	n.reasons = append(n.reasons, reason)
	return nil
}

// enable runs setup + enable for a signer and returns the secret and backup codes.
func (r *rig) enable(t *testing.T, p authctx.Principal) (secret string, codes []string) {
	t.Helper()
	ctx := context.Background()
	setup, err := r.svc.SetupTwoFactor(ctx, p, "correct-horse")
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	codes, err = r.svc.EnableTwoFactor(ctx, p, authtest.TOTPCode(setup.Secret, r.clk.now()))
	if err != nil {
		t.Fatalf("enable: %v", err)
	}
	// Move to the next step so the enrollment code cannot be mistaken for a replay in later checks.
	r.clk.advance(30 * time.Second)
	return setup.Secret, codes
}

func TestTwoFactor_SetupEnableStatus(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	p := r.signer(t, "dr@example.com")

	if st, err := r.svc.TwoFactorStatus(ctx, p); err != nil || st.Enabled {
		t.Fatalf("status before: %v %+v", err, st)
	}
	if _, err := r.svc.SetupTwoFactor(ctx, p, "wrong-password"); !errors.Is(err, domain.ErrWrongPassword) {
		t.Fatalf("wrong password: %v", err)
	}
	if _, err := r.svc.SetupTwoFactor(ctx, authctx.Principal{UserID: p.UserID}, "correct-horse"); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("no facility: %v", err)
	}
	if _, err := r.svc.EnableTwoFactor(ctx, p, "123456"); !errors.Is(err, domain.ErrTwoStepSetupMissing) {
		t.Fatalf("enable without setup: %v", err)
	}
	setup, err := r.svc.SetupTwoFactor(ctx, p, "correct-horse")
	wantURI := "otpauth://totp/Medikmu:dr%40example.com?secret=" + setup.Secret + "&issuer=Medikmu&digits=6&period=30"
	if err != nil || len(setup.Secret) != 32 || setup.ExpiresIn != 600 || setup.URI != wantURI {
		t.Fatalf("setup: %v %+v", err, setup)
	}
	if _, err := r.svc.EnableTwoFactor(ctx, p, "000000"); !errors.Is(err, domain.ErrOTPInvalid) {
		t.Fatalf("wrong code: %v", err)
	}
	codes, err := r.svc.EnableTwoFactor(ctx, p, authtest.TOTPCode(setup.Secret, r.clk.now()))
	if err != nil || len(codes) != 10 {
		t.Fatalf("enable: %v %v", err, codes)
	}
	for _, c := range codes {
		if len(c) != 9 || c[4] != '-' {
			t.Fatalf("code format: %q", c)
		}
	}
	st, err := r.svc.TwoFactorStatus(ctx, p)
	if err != nil || !st.Enabled || st.BackupCodesRemaining != 10 || st.EnabledAt == nil {
		t.Fatalf("status after: %v %+v", err, st)
	}
	if sec, _ := r.svc.Security(ctx, p); !sec.TwoStepEnabled {
		t.Fatal("security settings do not report two-step as on")
	}
	if _, err := r.svc.SetupTwoFactor(ctx, p, "correct-horse"); !errors.Is(err, domain.ErrTwoStepAlreadyEnabled) {
		t.Fatalf("setup again: %v", err)
	}
}

func TestTwoFactor_SetupExpires(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	p := r.signer(t, "dr@example.com")
	setup, _ := r.svc.SetupTwoFactor(ctx, p, "correct-horse")
	r.clk.advance(domain.TOTPSetupTTL + time.Second)
	if _, err := r.svc.EnableTwoFactor(ctx, p, authtest.TOTPCode(setup.Secret, r.clk.now())); !errors.Is(err, domain.ErrTwoStepSetupMissing) {
		t.Fatalf("expired setup: %v", err)
	}
	// A new setup replaces the old secret.
	again, _ := r.svc.SetupTwoFactor(ctx, p, "correct-horse")
	if again.Secret == setup.Secret {
		t.Fatal("secret reused")
	}
}

func TestTwoFactor_EnableRevokesOtherSessionsAndNotifies(t *testing.T) {
	r := newRig(t)
	n := &notices{}
	svc, err := service.New(r.st, service.Config{JWTSecret: secret, AccessTTL: 15 * time.Minute, RefreshTTL: 24 * time.Hour, Now: r.clk.now, Notifier: n})
	if err != nil {
		t.Fatal(err)
	}
	r.svc = svc
	ctx := context.Background()
	p := r.signer(t, "dr@example.com")
	if _, err := svc.Login(ctx, "dr@example.com", "correct-horse"); err != nil {
		t.Fatal(err)
	}
	if list, _ := svc.Sessions(ctx, p); len(list) != 2 {
		t.Fatalf("sessions before: %d", len(list))
	}
	secretB32, codes := r.enable(t, p)
	if list, _ := svc.Sessions(ctx, p); len(list) != 1 || !list[0].Current {
		t.Fatalf("sessions after enable: %+v", list)
	}
	if err := svc.DisableTwoFactor(ctx, p, "correct-horse", codes[0]); err != nil {
		t.Fatal(err)
	}
	_ = secretB32
	if len(n.reasons) != 2 || n.reasons[0] != "two_factor_enabled" || n.reasons[1] != "two_factor_disabled" {
		t.Fatalf("notifications: %v", n.reasons)
	}
}

func TestTwoFactor_LoginChallengeFlow(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	p := r.signer(t, "dr@example.com")

	// Without 2FA the response is unchanged.
	if res, err := r.svc.SignIn(ctx, service.LoginInput{Email: "dr@example.com", Password: "correct-horse"}); err != nil || res.Pair == nil || res.Challenge != nil {
		t.Fatalf("plain sign in: %v %+v", err, res)
	}
	secretB32, _ := r.enable(t, p)

	res, err := r.svc.SignIn(ctx, service.LoginInput{Email: "dr@example.com", Password: "correct-horse"})
	if err != nil || res.Pair != nil || res.Challenge == nil || !strings.HasPrefix(res.Challenge.Token, "chl_") || res.Challenge.ExpiresIn != 300 {
		t.Fatalf("challenge: %v %+v", err, res)
	}
	if _, err := r.svc.Login(ctx, "dr@example.com", "correct-horse"); !errors.Is(err, domain.ErrTwoFactorRequired) {
		t.Fatalf("password-only Login: %v", err)
	}
	// A wrong password still fails the same way, without a challenge.
	if _, err := r.svc.SignIn(ctx, service.LoginInput{Email: "dr@example.com", Password: "nope-nope-nope"}); !errors.Is(err, domain.ErrInvalidCredentials) {
		t.Fatalf("wrong password: %v", err)
	}

	code := authtest.TOTPCode(secretB32, r.clk.now())
	pair, device, err := r.svc.LoginTwoFactor(ctx, service.LoginTwoFactorInput{ChallengeToken: res.Challenge.Token, Code: code, RememberDevice: true})
	if err != nil || pair.AccessToken == "" || !strings.HasPrefix(device, "dvc_") {
		t.Fatalf("second step: %v %+v %q", err, pair, device)
	}
	// Challenge is single use.
	if _, _, err := r.svc.LoginTwoFactor(ctx, service.LoginTwoFactorInput{ChallengeToken: res.Challenge.Token, Code: code}); !errors.Is(err, domain.ErrChallengeExpired) {
		t.Fatalf("challenge reuse: %v", err)
	}
	// The remembered device skips the second step; another token does not.
	if res, err := r.svc.SignIn(ctx, service.LoginInput{Email: "dr@example.com", Password: "correct-horse", DeviceToken: device}); err != nil || res.Pair == nil {
		t.Fatalf("trusted device: %v %+v", err, res)
	}
	if res, _ := r.svc.SignIn(ctx, service.LoginInput{Email: "dr@example.com", Password: "correct-horse", DeviceToken: "dvc_forged"}); res.Challenge == nil {
		t.Fatal("forged device token skipped the second step")
	}
	r.clk.advance(domain.TrustedDeviceTTL + time.Minute)
	if res, _ := r.svc.SignIn(ctx, service.LoginInput{Email: "dr@example.com", Password: "correct-horse", DeviceToken: device}); res.Challenge == nil {
		t.Fatal("expired device token skipped the second step")
	}
}

func TestTwoFactor_ReplayBackupCodesAndExpiry(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	p := r.signer(t, "dr@example.com")
	secretB32, codes := r.enable(t, p)
	challenge := func() string {
		res, err := r.svc.SignIn(ctx, service.LoginInput{Email: "dr@example.com", Password: "correct-horse"})
		if err != nil || res.Challenge == nil {
			t.Fatalf("challenge: %v", err)
		}
		return res.Challenge.Token
	}

	code := authtest.TOTPCode(secretB32, r.clk.now())
	if _, _, err := r.svc.LoginTwoFactor(ctx, service.LoginTwoFactorInput{ChallengeToken: challenge(), Code: code}); err != nil {
		t.Fatal(err)
	}
	// The same authenticator code (same 30 s step) cannot be used twice.
	if _, _, err := r.svc.LoginTwoFactor(ctx, service.LoginTwoFactorInput{ChallengeToken: challenge(), Code: code}); !errors.Is(err, domain.ErrOTPInvalid) {
		t.Fatalf("replayed code: %v", err)
	}
	// Backup codes work once, in any case and with or without the dash.
	bc := strings.ToLower(strings.ReplaceAll(codes[0], "-", ""))
	if _, _, err := r.svc.LoginTwoFactor(ctx, service.LoginTwoFactorInput{ChallengeToken: challenge(), Code: bc}); err != nil {
		t.Fatalf("backup code: %v", err)
	}
	if _, _, err := r.svc.LoginTwoFactor(ctx, service.LoginTwoFactorInput{ChallengeToken: challenge(), Code: codes[0]}); !errors.Is(err, domain.ErrOTPInvalid) {
		t.Fatalf("reused backup code: %v", err)
	}
	if st, _ := r.svc.TwoFactorStatus(ctx, p); st.BackupCodesRemaining != 9 {
		t.Fatalf("remaining: %d", st.BackupCodesRemaining)
	}
	// Challenges expire.
	tok := challenge()
	r.clk.advance(domain.ChallengeTTL + time.Second)
	if _, _, err := r.svc.LoginTwoFactor(ctx, service.LoginTwoFactorInput{ChallengeToken: tok, Code: authtest.TOTPCode(secretB32, r.clk.now())}); !errors.Is(err, domain.ErrChallengeExpired) {
		t.Fatalf("expired challenge: %v", err)
	}
	if _, _, err := r.svc.LoginTwoFactor(ctx, service.LoginTwoFactorInput{ChallengeToken: "chl_unknown", Code: "123456"}); !errors.Is(err, domain.ErrChallengeExpired) {
		t.Fatalf("unknown challenge: %v", err)
	}
}

func TestTwoFactor_WrongCodesThrottleTheAccount(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	p := r.signer(t, "dr@example.com")
	secretB32, _ := r.enable(t, p)
	res, _ := r.svc.SignIn(ctx, service.LoginInput{Email: "dr@example.com", Password: "correct-horse"})
	// The challenge allows 5 wrong codes; they also count toward the login lock (5 failures lock the account).
	for i := range domain.LockoutAfter {
		if _, _, err := r.svc.LoginTwoFactor(ctx, service.LoginTwoFactorInput{ChallengeToken: res.Challenge.Token, Code: "000000"}); !errors.Is(err, domain.ErrOTPInvalid) {
			t.Fatalf("wrong #%d: %v", i, err)
		}
	}
	var rl *domain.RateLimitError
	if _, _, err := r.svc.LoginTwoFactor(ctx, service.LoginTwoFactorInput{ChallengeToken: res.Challenge.Token, Code: authtest.TOTPCode(secretB32, r.clk.now())}); !errors.As(err, &rl) || rl.Code != "too_many_attempts" {
		t.Fatalf("locked account: %v", err)
	}
	// The same counter blocks password sign-in too.
	if _, err := r.svc.SignIn(ctx, service.LoginInput{Email: "dr@example.com", Password: "correct-horse"}); !errors.As(err, &rl) {
		t.Fatalf("sign in while locked: %v", err)
	}
}

func TestTwoFactor_ChallengeAttemptCap(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	p := r.signer(t, "dr@example.com")
	secretB32, _ := r.enable(t, p)
	res, _ := r.svc.SignIn(ctx, service.LoginInput{Email: "dr@example.com", Password: "correct-horse"})
	for range domain.ChallengeMaxTries {
		_, _, _ = r.svc.LoginTwoFactor(ctx, service.LoginTwoFactorInput{ChallengeToken: res.Challenge.Token, Code: "000000"})
	}
	// Once the 1-minute account lock lapses, the spent challenge still refuses even the right code.
	r.clk.advance(61 * time.Second)
	_, _, err := r.svc.LoginTwoFactor(ctx, service.LoginTwoFactorInput{ChallengeToken: res.Challenge.Token, Code: authtest.TOTPCode(secretB32, r.clk.now())})
	if !errors.Is(err, domain.ErrChallengeExpired) {
		t.Fatalf("spent challenge: %v", err)
	}
}

func TestTwoFactor_BackupCodesRegenerateAndDisable(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	p := r.signer(t, "dr@example.com")
	if _, err := r.svc.RegenerateBackupCodes(ctx, p, "correct-horse"); !errors.Is(err, domain.ErrTwoStepNotEnabled) {
		t.Fatalf("regenerate before enable: %v", err)
	}
	if err := r.svc.DisableTwoFactor(ctx, p, "correct-horse", "123456"); !errors.Is(err, domain.ErrTwoStepNotEnabled) {
		t.Fatalf("disable before enable: %v", err)
	}
	secretB32, old := r.enable(t, p)
	if _, err := r.svc.RegenerateBackupCodes(ctx, p, "wrong-password"); !errors.Is(err, domain.ErrWrongPassword) {
		t.Fatalf("regenerate wrong password: %v", err)
	}
	fresh, err := r.svc.RegenerateBackupCodes(ctx, p, "correct-horse")
	if err != nil || len(fresh) != 10 || fresh[0] == old[0] {
		t.Fatalf("regenerate: %v %v", err, fresh)
	}
	if err := r.svc.DisableTwoFactor(ctx, p, "correct-horse", old[0]); !errors.Is(err, domain.ErrOTPInvalid) {
		t.Fatalf("old backup code accepted: %v", err)
	}
	if err := r.svc.DisableTwoFactor(ctx, p, "wrong-password", authtest.TOTPCode(secretB32, r.clk.now())); !errors.Is(err, domain.ErrWrongPassword) {
		t.Fatalf("disable wrong password: %v", err)
	}
	if err := r.svc.DisableTwoFactor(ctx, p, "correct-horse", authtest.TOTPCode(secretB32, r.clk.now())); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if st, _ := r.svc.TwoFactorStatus(ctx, p); st.Enabled {
		t.Fatal("still enabled")
	}
	if sec, _ := r.svc.Security(ctx, p); sec.TwoStepEnabled {
		t.Fatal("settings still report two-step as on")
	}
	// Sign-in is single step again, and enrollment can start over.
	if res, err := r.svc.SignIn(ctx, service.LoginInput{Email: "dr@example.com", Password: "correct-horse"}); err != nil || res.Pair == nil {
		t.Fatalf("sign in after disable: %v %+v", err, res)
	}
	if _, err := r.svc.SetupTwoFactor(ctx, p, "correct-horse"); err != nil {
		t.Fatalf("setup again: %v", err)
	}
}
