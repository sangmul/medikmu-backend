package service_test

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/auth/authtest"
	"github.com/sangmul/medikmu-backend/internal/auth/domain"
	"github.com/sangmul/medikmu-backend/internal/auth/service"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/mailer"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type rig struct {
	svc  *service.Service
	st   *authtest.MemStore
	mail *mailer.Memory
	clk  *clock
}

func newRig(t *testing.T) *rig {
	t.Helper()
	st := authtest.NewMemStore()
	mm := &mailer.Memory{}
	clk := &clock{t: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)}
	svc, err := service.New(st, service.Config{
		JWTSecret: secret, Issuer: "medikmu-test",
		AccessTTL: 15 * time.Minute, RefreshTTL: 24 * time.Hour,
		Mailer: mm, MailSync: true, Now: clk.now,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &rig{svc: svc, st: st, mail: mm, clk: clk}
}

var codeRe = regexp.MustCompile(`\b(\d{6})\b`)

// lastCode returns the 6-digit code in the most recent e-mail to `to`.
func (r *rig) lastCode(t *testing.T, to string) string {
	t.Helper()
	msgs := r.mail.Messages()
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].To == to {
			if m := codeRe.FindString(msgs[i].Body); m != "" {
				return m
			}
		}
	}
	t.Fatalf("no code mailed to %s", to)
	return ""
}

func (r *rig) signUp(t *testing.T, email string) string {
	t.Helper()
	pair, err := r.svc.Register(context.Background(), service.RegisterInput{Email: email, Password: "correct-horse", FullName: "Anindya"})
	if err != nil {
		t.Fatal(err)
	}
	p, err := r.svc.VerifyAccessToken(pair.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	return p.UserID
}

const strongPw = "Kopi-Susu-Tanpa-Gula-2026"

func TestForgotPasswordDoesNotRevealAccounts(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.signUp(t, "anindya@mail.com")

	known, err1 := r.svc.ForgotPassword(ctx, "anindya@mail.com")
	unknown, err2 := r.svc.ForgotPassword(ctx, "ghost@mail.com")
	if err1 != nil || err2 != nil || known != unknown {
		t.Fatalf("responses differ: %+v %v / %+v %v", known, err1, unknown, err2)
	}
	if got := r.mail.Messages(); len(got) != 1 || got[0].To != "anindya@mail.com" {
		t.Fatalf("only the registered address gets mail: %+v", got)
	}
	// The hourly cap applies identically to both: the 6th request in an hour is limited for each.
	for _, email := range []string{"anindya@mail.com", "ghost@mail.com"} {
		var rl *domain.RateLimitError
		var last error
		for range 6 {
			r.clk.advance(61 * time.Second)
			_, last = r.svc.ForgotPassword(ctx, email)
		}
		if !errors.As(last, &rl) || rl.Code != "too_many_requests" {
			t.Errorf("%s: want too_many_requests on the 6th request, got %v", email, last)
		}
	}
}

func TestForgotPasswordValidatesEmailAndCooldown(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	var ve *domain.ValidationError
	if _, err := r.svc.ForgotPassword(ctx, "nope"); !errors.As(err, &ve) || ve.Fields["email"] == "" {
		t.Fatalf("want validation error, got %v", err)
	}
	r.signUp(t, "a@mail.com")
	_, _ = r.svc.ForgotPassword(ctx, "a@mail.com")
	_, _ = r.svc.ForgotPassword(ctx, "a@mail.com") // inside the 60s cooldown: no second mail
	if n := len(r.mail.Messages()); n != 1 {
		t.Fatalf("cooldown: want 1 mail, got %d", n)
	}
}

func TestResetPasswordFlowRevokesSessionsAndTokenIsSingleUse(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	uid := r.signUp(t, "anindya@mail.com")
	if _, err := r.svc.Login(ctx, "anindya@mail.com", "correct-horse"); err != nil {
		t.Fatal(err)
	}
	if r.st.ActiveFamilies(uid) != 2 {
		t.Fatalf("setup: want 2 sessions")
	}

	if _, err := r.svc.ForgotPassword(ctx, "anindya@mail.com"); err != nil {
		t.Fatal(err)
	}
	code := r.lastCode(t, "anindya@mail.com")
	res, err := r.svc.VerifyOTP(ctx, service.VerifyInput{Purpose: domain.PurposePasswordReset, Email: "anindya@mail.com", Code: code})
	if err != nil || !strings.HasPrefix(res.ResetToken, "rst_") || res.ExpiresIn != 600 {
		t.Fatalf("verify: %v %+v", err, res)
	}
	// the code is single use
	if _, err := r.svc.VerifyOTP(ctx, service.VerifyInput{Purpose: domain.PurposePasswordReset, Email: "anindya@mail.com", Code: code}); !errors.Is(err, domain.ErrOTPInvalid) {
		t.Fatalf("reused code: %v", err)
	}

	// weak password does not burn the token
	var ve *domain.ValidationError
	if err := r.svc.ResetPassword(ctx, res.ResetToken, "short"); !errors.As(err, &ve) || ve.Code != "weak_password" {
		t.Fatalf("weak: %v", err)
	}
	if err := r.svc.ResetPassword(ctx, res.ResetToken, strongPw); err != nil {
		t.Fatal(err)
	}
	if r.st.ActiveFamilies(uid) != 0 {
		t.Fatal("reset must revoke every session")
	}
	if err := r.svc.ResetPassword(ctx, res.ResetToken, strongPw+"x"); !errors.Is(err, domain.ErrResetTokenInvalid) {
		t.Fatalf("token reuse: %v", err)
	}
	if _, err := r.svc.Login(ctx, "anindya@mail.com", "correct-horse"); !errors.Is(err, domain.ErrInvalidCredentials) {
		t.Fatalf("old password must stop working: %v", err)
	}
	if _, err := r.svc.Login(ctx, "anindya@mail.com", strongPw); err != nil {
		t.Fatalf("new password: %v", err)
	}
	if !hasEvent(r.st, domain.EventPasswordReset) {
		t.Error("password_reset event missing")
	}
}

func TestResetTokenExpiresAndGarbageRejected(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.signUp(t, "a@mail.com")
	_, _ = r.svc.ForgotPassword(ctx, "a@mail.com")
	res, err := r.svc.VerifyOTP(ctx, service.VerifyInput{Purpose: domain.PurposePasswordReset, Email: "a@mail.com", Code: r.lastCode(t, "a@mail.com")})
	if err != nil {
		t.Fatal(err)
	}
	r.clk.advance(11 * time.Minute)
	if err := r.svc.ResetPassword(ctx, res.ResetToken, strongPw); !errors.Is(err, domain.ErrResetTokenInvalid) {
		t.Fatalf("expired: %v", err)
	}
	for _, tok := range []string{"", "rst_nope", "not-a-token"} {
		if err := r.svc.ResetPassword(ctx, tok, strongPw); !errors.Is(err, domain.ErrResetTokenInvalid) {
			t.Errorf("%q: %v", tok, err)
		}
	}
}

func TestOTPHashedExpiresAndBurnsAfterFiveWrongTries(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.signUp(t, "a@mail.com")
	_, _ = r.svc.ForgotPassword(ctx, "a@mail.com")
	code := r.lastCode(t, "a@mail.com")
	for _, o := range r.st.OTPs() {
		if strings.Contains(o.CodeHash, code) || o.CodeHash == code {
			t.Fatal("code must not be stored in the clear")
		}
	}
	in := service.VerifyInput{Purpose: domain.PurposePasswordReset, Email: "a@mail.com", Code: "000000"}
	if code == "000000" {
		in.Code = "111111"
	}
	for i := 1; i <= 4; i++ {
		if _, err := r.svc.VerifyOTP(ctx, in); !errors.Is(err, domain.ErrOTPInvalid) {
			t.Fatalf("try %d: %v", i, err)
		}
	}
	if _, err := r.svc.VerifyOTP(ctx, in); !errors.Is(err, domain.ErrOTPAttemptsExceeded) {
		t.Fatalf("5th wrong try must burn the code: %v", err)
	}
	// even the right code no longer works
	in.Code = code
	if _, err := r.svc.VerifyOTP(ctx, in); err == nil {
		t.Fatal("burned code accepted")
	}

	// expiry
	r.clk.advance(2 * time.Minute)
	_, _ = r.svc.ForgotPassword(ctx, "a@mail.com")
	code = r.lastCode(t, "a@mail.com")
	r.clk.advance(11 * time.Minute)
	in.Code = code
	if _, err := r.svc.VerifyOTP(ctx, in); !errors.Is(err, domain.ErrOTPExpired) {
		t.Fatalf("expired: %v", err)
	}
}

func TestNewCodeInvalidatesTheOldOne(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.signUp(t, "a@mail.com")
	_, _ = r.svc.ForgotPassword(ctx, "a@mail.com")
	old := r.lastCode(t, "a@mail.com")
	r.clk.advance(61 * time.Second)
	_, _ = r.svc.ForgotPassword(ctx, "a@mail.com")
	fresh := r.lastCode(t, "a@mail.com")
	if old == fresh {
		t.Skip("random collision")
	}
	if _, err := r.svc.VerifyOTP(ctx, service.VerifyInput{Purpose: domain.PurposePasswordReset, Email: "a@mail.com", Code: old}); err == nil {
		t.Fatal("old code must stop working")
	}
}

func TestChangePasswordKeepsCurrentSessionOnly(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	pair := r.signUp2(t, "anindya@mail.com")
	other, err := r.svc.Login(ctx, "anindya@mail.com", "correct-horse")
	if err != nil {
		t.Fatal(err)
	}
	p, _ := r.svc.VerifyAccessToken(pair.AccessToken)
	if p.SessionID == "" {
		t.Fatal("access token must carry the session id")
	}

	var ve *domain.ValidationError
	if err := r.svc.ChangePassword(ctx, p.UserID, p.SessionID, "correct-horse", "correct-horse"); !errors.As(err, &ve) {
		t.Fatalf("same password: %v", err)
	}
	if err := r.svc.ChangePassword(ctx, p.UserID, p.SessionID, "correct-horse", "anindya-2026-xyz"); !errors.As(err, &ve) {
		t.Fatalf("e-mail local part: %v", err)
	}
	if err := r.svc.ChangePassword(ctx, p.UserID, p.SessionID, "wrong", strongPw); !errors.Is(err, domain.ErrWrongPassword) {
		t.Fatalf("wrong current: %v", err)
	}
	if err := r.svc.ChangePassword(ctx, p.UserID, p.SessionID, "correct-horse", strongPw); err != nil {
		t.Fatal(err)
	}
	if _, err := r.svc.Refresh(ctx, other.RefreshToken); !errors.Is(err, domain.ErrInvalidToken) {
		t.Fatalf("other session must be revoked: %v", err)
	}
	if _, err := r.svc.Refresh(ctx, pair.RefreshToken); err != nil {
		t.Fatalf("current session must survive: %v", err)
	}
	if !hasEvent(r.st, domain.EventPasswordChange) {
		t.Error("password_changed event missing")
	}
}

func (r *rig) signUp2(t *testing.T, email string) domain.TokenPair {
	t.Helper()
	pair, err := r.svc.Register(context.Background(), service.RegisterInput{Email: email, Password: "correct-horse", FullName: "Anindya"})
	if err != nil {
		t.Fatal(err)
	}
	return pair
}

func TestEmailVerification(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	uid := r.signUp(t, "anindya@mail.com")

	sent, err := r.svc.SendEmailVerification(ctx, uid)
	if err != nil || sent.Message != "Kode verifikasi telah dikirim ke an***@mail.com." || sent.ResendAfterSeconds != 60 {
		t.Fatalf("send: %v %+v", err, sent)
	}
	var rl *domain.RateLimitError
	if _, err := r.svc.SendEmailVerification(ctx, uid); !errors.As(err, &rl) {
		t.Fatalf("resend inside cooldown: %v", err)
	}
	code := r.lastCode(t, "anindya@mail.com")
	if _, err := r.svc.VerifyOTP(ctx, service.VerifyInput{Purpose: domain.PurposeEmailVerification, Code: code}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("anonymous: %v", err)
	}
	res, err := r.svc.VerifyOTP(ctx, service.VerifyInput{Purpose: domain.PurposeEmailVerification, Code: code, UserID: uid})
	if err != nil || !res.EmailVerified {
		t.Fatalf("verify: %v %+v", err, res)
	}
	me, _ := r.svc.Me(ctx, uid)
	if !me.User.EmailVerified {
		t.Fatal("Me must show email_verified")
	}
	if _, err := r.svc.SendEmailVerification(ctx, uid); !errors.Is(err, domain.ErrEmailAlreadyVerified) {
		t.Fatalf("already verified: %v", err)
	}
}

func TestEmailChange(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	uid := r.signUp(t, "anindya@mail.com")
	r.signUp(t, "taken@mail.com")

	var ve *domain.ValidationError
	if _, err := r.svc.RequestEmailChange(ctx, uid, "bad", "correct-horse"); !errors.As(err, &ve) {
		t.Fatalf("invalid: %v", err)
	}
	if _, err := r.svc.RequestEmailChange(ctx, uid, "dr.anindya@klinikku.id", "wrong"); !errors.Is(err, domain.ErrWrongPassword) {
		t.Fatalf("wrong password: %v", err)
	}
	if _, err := r.svc.RequestEmailChange(ctx, uid, "taken@mail.com", "correct-horse"); !errors.Is(err, domain.ErrEmailTaken) {
		t.Fatalf("taken: %v", err)
	}
	if _, err := r.svc.RequestEmailChange(ctx, uid, "dr.anindya@klinikku.id", "correct-horse"); err != nil {
		t.Fatal(err)
	}
	// code to the new address, notice (no code) to the old one
	code := r.lastCode(t, "dr.anindya@klinikku.id")
	var notice bool
	for _, m := range r.mail.Messages() {
		if m.To == "anindya@mail.com" && !codeRe.MatchString(m.Body) {
			notice = true
		}
	}
	if !notice {
		t.Fatal("old address must get a notice without a code")
	}
	if me, _ := r.svc.Me(ctx, uid); me.User.Email != "anindya@mail.com" {
		t.Fatal("e-mail must not change before the code is confirmed")
	}
	res, err := r.svc.VerifyOTP(ctx, service.VerifyInput{Purpose: domain.PurposeEmailChange, Code: code, UserID: uid})
	if err != nil || res.Email != "dr.anindya@klinikku.id" {
		t.Fatalf("confirm: %v %+v", err, res)
	}
	me, _ := r.svc.Me(ctx, uid)
	if me.User.Email != "dr.anindya@klinikku.id" || !me.User.EmailVerified {
		t.Fatalf("after confirm: %+v", me.User)
	}
	if _, err := r.svc.Login(ctx, "dr.anindya@klinikku.id", "correct-horse"); err != nil {
		t.Fatalf("login with new e-mail: %v", err)
	}
}

func TestLoginThrottlingIsIdenticalForUnknownEmailsAndResets(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.signUp(t, "anindya@mail.com")

	for _, email := range []string{"anindya@mail.com", "ghost@mail.com"} {
		for i := 1; i <= 5; i++ {
			if _, err := r.svc.Login(ctx, email, "wrong-password"); !errors.Is(err, domain.ErrInvalidCredentials) {
				t.Fatalf("%s try %d: %v", email, i, err)
			}
		}
		var rl *domain.RateLimitError
		_, err := r.svc.Login(ctx, email, "correct-horse")
		if !errors.As(err, &rl) || rl.Code != "too_many_attempts" || rl.RetryAfter != time.Minute {
			t.Fatalf("%s: want 1 minute lock even with the right password, got %v", email, err)
		}
	}

	r.clk.advance(61 * time.Second)
	if _, err := r.svc.Login(ctx, "anindya@mail.com", "wrong-password"); !errors.Is(err, domain.ErrInvalidCredentials) {
		t.Fatalf("after the lock: %v", err)
	}
	var rl *domain.RateLimitError
	if _, err := r.svc.Login(ctx, "anindya@mail.com", "correct-horse"); !errors.As(err, &rl) || rl.RetryAfter != 2*time.Minute {
		t.Fatalf("backoff must double: %v", err)
	}
	r.clk.advance(3 * time.Minute)
	if _, err := r.svc.Login(ctx, "anindya@mail.com", "correct-horse"); err != nil {
		t.Fatalf("success after the lock: %v", err)
	}
	// success resets the counter: a single failure no longer locks
	if _, err := r.svc.Login(ctx, "anindya@mail.com", "wrong-password"); !errors.Is(err, domain.ErrInvalidCredentials) {
		t.Fatal(err)
	}
	if _, err := r.svc.Login(ctx, "anindya@mail.com", "correct-horse"); err != nil {
		t.Fatalf("counter must reset on success: %v", err)
	}
}

func TestAuthEventsRecordedWithoutPlainEmailForUnknownUsers(t *testing.T) {
	r := newRig(t)
	ctx := domain.WithClient(context.Background(), domain.ClientInfo{IP: "203.0.113.9", UserAgent: "test-agent"})
	r.signUp(t, "anindya@mail.com")
	_, _ = r.svc.Login(ctx, "anindya@mail.com", "correct-horse")
	_, _ = r.svc.Login(ctx, "ghost@mail.com", "x")
	var okEv, failEv int
	for _, e := range r.st.Events() {
		if strings.Contains(e.EmailHash, "@") {
			t.Fatalf("plain e-mail in event: %+v", e)
		}
		switch e.Kind {
		case domain.EventSignIn:
			okEv++
			if e.IP != "203.0.113.9" || e.UserAgent != "test-agent" || e.UserID == "" {
				t.Errorf("sign_in event: %+v", e)
			}
		case domain.EventSignInFailed:
			failEv++
			if e.UserID != "" {
				t.Errorf("unknown user must have no user id: %+v", e)
			}
		}
	}
	if okEv != 1 || failEv != 1 {
		t.Fatalf("want 1 sign_in and 1 sign_in_failed, got %d/%d", okEv, failEv)
	}
}

func TestChangePasswordWrongCurrentCountsTowardThrottle(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	pair := r.signUp2(t, "anindya@mail.com")
	p, _ := r.svc.VerifyAccessToken(pair.AccessToken)
	for range 5 {
		_ = r.svc.ChangePassword(ctx, p.UserID, p.SessionID, "wrong", strongPw)
	}
	var rl *domain.RateLimitError
	if err := r.svc.ChangePassword(ctx, p.UserID, p.SessionID, "correct-horse", strongPw); !errors.As(err, &rl) {
		t.Fatalf("want throttled, got %v", err)
	}
}

func hasEvent(st *authtest.MemStore, kind string) bool {
	for _, e := range st.Events() {
		if e.Kind == kind {
			return true
		}
	}
	return false
}

func TestVerifyPassword(t *testing.T) {
	r := newRig(t)
	au := &audit.Memory{}
	svc, err := service.New(r.st, service.Config{
		JWTSecret: secret, Issuer: "medikmu-test", AccessTTL: 15 * time.Minute, RefreshTTL: 24 * time.Hour,
		Mailer: r.mail, MailSync: true, Now: r.clk.now, Audit: au,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	pair := r.signUp2(t, "anindya@mail.com")
	who, _ := svc.VerifyAccessToken(pair.AccessToken)

	if err := svc.VerifyPassword(ctx, who, "correct-horse"); err != nil {
		t.Fatalf("right password: %v", err)
	}
	if err := svc.VerifyPassword(ctx, who, "wrong"); !errors.Is(err, domain.ErrPasswordInvalid) {
		t.Fatalf("wrong password: %v", err)
	}
	// No session was created: still exactly the sessions the sign-up made.
	if err := svc.VerifyPassword(ctx, authctx.Principal{}, "x"); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("anonymous: %v", err)
	}

	entries := au.Entries
	if len(entries) != 2 {
		t.Fatalf("want 2 audit rows, got %d", len(entries))
	}
	for _, e := range entries {
		if e.Action != "auth.password.verify" || e.ResourceID != who.UserID {
			t.Fatalf("audit: %+v", e)
		}
		if strings.Contains(fmt.Sprint(e), "correct-horse") || strings.Contains(fmt.Sprint(e), "wrong") {
			t.Fatalf("audit leaks the password: %+v", e)
		}
	}

	// The failures share the login counters: after enough wrong guesses even the right password is throttled, and
	// the same lock applies to POST /auth/login.
	for range 5 {
		_ = svc.VerifyPassword(ctx, who, "wrong")
	}
	var rl *domain.RateLimitError
	if err := svc.VerifyPassword(ctx, who, "correct-horse"); !errors.As(err, &rl) {
		t.Fatalf("want throttled, got %v", err)
	}
	if _, err := svc.Login(ctx, "anindya@mail.com", "correct-horse"); !errors.As(err, &rl) {
		t.Fatalf("login must share the lock, got %v", err)
	}
}
