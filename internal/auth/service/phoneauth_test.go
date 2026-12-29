package service_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/auth/authtest"
	"github.com/sangmul/medikmu-backend/internal/auth/domain"
	"github.com/sangmul/medikmu-backend/internal/auth/service"
	"github.com/sangmul/medikmu-backend/internal/platform/mailer"
	"github.com/sangmul/medikmu-backend/internal/platform/sms"
)

type phoneRig struct {
	*rig
	sms     *sms.Memory
	avatars authtest.FakeAvatars
}

func newPhoneRig(t *testing.T) *phoneRig {
	t.Helper()
	st := authtest.NewMemStore()
	mm, sm := &mailer.Memory{}, &sms.Memory{}
	clk := &clock{t: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)}
	av := authtest.FakeAvatars{Owned: map[string]string{}}
	svc, err := service.New(st, service.Config{
		JWTSecret: secret, Issuer: "medikmu-test", AccessTTL: 15 * time.Minute, RefreshTTL: 24 * time.Hour,
		Mailer: mm, MailSync: true, Now: clk.now, SMS: sm, Avatars: av,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &phoneRig{rig: &rig{svc: svc, st: st, mail: mm, clk: clk}, sms: sm, avatars: av}
}

// smsCode returns the code in the most recent SMS.
func (r *phoneRig) smsCode(t *testing.T) string {
	t.Helper()
	msgs := r.sms.Messages()
	if len(msgs) == 0 {
		t.Fatal("no sms sent")
	}
	return codeRe.FindString(msgs[len(msgs)-1].Body)
}

// phoneSignUp runs the whole sign-up and returns the new user's ID.
func (r *phoneRig) phoneSignUp(t *testing.T, phone, name string) string {
	t.Helper()
	ctx := context.Background()
	sent, err := r.svc.RequestPhoneOTP(ctx, phone, service.PhoneSignIn, "")
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	res, err := r.svc.VerifyPhoneOTP(ctx, sent.OTPID, r.smsCode(t), "")
	if err != nil || res.Kind != service.PhoneKindRegistration {
		t.Fatalf("verify: %+v %v", res, err)
	}
	pair, err := r.svc.RegisterPhone(ctx, service.RegisterPhoneInput{Token: res.RegistrationToken, FullName: name, Consent: true})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	p, err := r.svc.VerifyAccessToken(pair.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	return p.UserID
}

func TestPhoneSignUpThenSignInAcrossSpellings(t *testing.T) {
	r := newPhoneRig(t)
	ctx := context.Background()
	uid := r.phoneSignUp(t, "0812-3344-5566", "Siti")

	me, err := r.svc.Me(ctx, uid)
	if err != nil {
		t.Fatal(err)
	}
	if me.User.Phone != "+6281233445566" || !me.User.PhoneVerified || me.User.Email != "" || me.User.PasswordHash != "" || me.User.Locale != "id" {
		t.Fatalf("new account: %+v", me.User)
	}

	// Sign in again with another spelling of the same number.
	r.clk.advance(2 * time.Minute)
	sent, err := r.svc.RequestPhoneOTP(ctx, "62 812 3344 5566", service.PhoneSignIn, "")
	if err != nil {
		t.Fatal(err)
	}
	res, err := r.svc.VerifyPhoneOTP(ctx, sent.OTPID, r.smsCode(t), "")
	if err != nil || res.Kind != service.PhoneKindSignedIn || res.Pair == nil {
		t.Fatalf("sign in: %+v %v", res, err)
	}
	if p, _ := r.svc.VerifyAccessToken(res.Pair.AccessToken); p.UserID != uid {
		t.Fatalf("signed in as %s, want %s", p.UserID, uid)
	}
	// The code is single use.
	if _, err := r.svc.VerifyPhoneOTP(ctx, sent.OTPID, r.smsCode(t), ""); !errors.Is(err, domain.ErrOTPInvalid) {
		t.Fatalf("reused code: %v", err)
	}
}

func TestPhoneOTPResponsesDoNotRevealAccounts(t *testing.T) {
	r := newPhoneRig(t)
	ctx := context.Background()
	r.phoneSignUp(t, "081233445566", "Siti")
	r.clk.advance(time.Hour) // clear the sign-up request from the hourly window

	known, err := r.svc.RequestPhoneOTP(ctx, "081233445566", service.PhoneResetPwd, "")
	if err != nil {
		t.Fatal(err)
	}
	sentBefore := len(r.sms.Messages())
	unknown, err := r.svc.RequestPhoneOTP(ctx, "081299990000", service.PhoneResetPwd, "")
	if err != nil {
		t.Fatal(err)
	}
	if known.OTPID == "" || unknown.OTPID == "" || known.ExpiresIn != unknown.ExpiresIn || known.ResendAfter != unknown.ResendAfter {
		t.Fatalf("different answers: %+v vs %+v", known, unknown)
	}
	if len(r.sms.Messages()) != sentBefore {
		t.Fatal("a code was sent to an unregistered phone")
	}
	// A guessed code on the unknown phone is just invalid.
	if _, err := r.svc.VerifyPhoneOTP(ctx, unknown.OTPID, "000000", ""); !errors.Is(err, domain.ErrOTPInvalid) {
		t.Fatalf("unknown phone verify: %v", err)
	}

	// Both phones hit the same hourly limit after the same number of requests.
	for _, phone := range []string{"081233445566", "081299990000"} {
		var err error
		for i := 0; i < 6 && err == nil; i++ {
			r.clk.advance(61 * time.Second)
			_, err = r.svc.RequestPhoneOTP(ctx, phone, service.PhoneResetPwd, "")
		}
		var rl *domain.RateLimitError
		if !errors.As(err, &rl) || rl.Code != "rate_limited" {
			t.Fatalf("%s: want rate_limited, got %v", phone, err)
		}
	}
}

func TestPhoneOTPLimits(t *testing.T) {
	r := newPhoneRig(t)
	ctx := context.Background()
	if _, err := r.svc.RequestPhoneOTP(ctx, "081233445566", service.PhoneSignIn, ""); err != nil {
		t.Fatal(err)
	}
	var rl *domain.RateLimitError
	if _, err := r.svc.RequestPhoneOTP(ctx, "081233445566", service.PhoneSignIn, ""); !errors.As(err, &rl) || rl.Code != "rate_limited" || rl.RetryAfter <= 0 {
		t.Fatalf("cooldown: %v", err)
	}

	// 20 codes per IP per hour, whatever the phone.
	ipCtx := domain.WithClient(ctx, domain.ClientInfo{IP: "203.0.113.9"})
	var err error
	for i := 0; i < 21 && err == nil; i++ {
		_, err = r.svc.RequestPhoneOTP(ipCtx, fmt.Sprintf("08124000%04d", i), service.PhoneSignIn, "")
		if err == nil && i == 19 {
			continue
		}
		if err != nil && i != 20 {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	if !errors.As(err, &rl) || rl.Code != "rate_limited" {
		t.Fatalf("per-ip limit: %v", err)
	}
	// Another IP is unaffected, and the window slides.
	if _, err := r.svc.RequestPhoneOTP(domain.WithClient(ctx, domain.ClientInfo{IP: "203.0.113.10"}), "081255550000", service.PhoneSignIn, ""); err != nil {
		t.Fatalf("other ip: %v", err)
	}
	r.clk.advance(time.Hour + time.Minute)
	if _, err := r.svc.RequestPhoneOTP(ipCtx, "081266660000", service.PhoneSignIn, ""); err != nil {
		t.Fatalf("after window: %v", err)
	}
}

func TestPhoneOTPWrongCodesBurnTheCode(t *testing.T) {
	r := newPhoneRig(t)
	ctx := context.Background()
	sent, _ := r.svc.RequestPhoneOTP(ctx, "081233445566", service.PhoneSignIn, "")
	good := r.smsCode(t)
	bad := "000000"
	if good == bad {
		bad = "111111"
	}
	for i := 1; i <= 4; i++ {
		if _, err := r.svc.VerifyPhoneOTP(ctx, sent.OTPID, bad, ""); !errors.Is(err, domain.ErrOTPInvalid) {
			t.Fatalf("try %d: %v", i, err)
		}
	}
	if _, err := r.svc.VerifyPhoneOTP(ctx, sent.OTPID, bad, ""); !errors.Is(err, domain.ErrOTPAttemptsExceeded) {
		t.Fatalf("5th: %v", err)
	}
	if _, err := r.svc.VerifyPhoneOTP(ctx, sent.OTPID, good, ""); !errors.Is(err, domain.ErrOTPInvalid) {
		t.Fatalf("burnt code still works: %v", err)
	}
}

func TestPhoneOTPExpiresAndBadIDs(t *testing.T) {
	r := newPhoneRig(t)
	ctx := context.Background()
	sent, _ := r.svc.RequestPhoneOTP(ctx, "081233445566", service.PhoneSignIn, "")
	code := r.smsCode(t)
	r.clk.advance(service.PhoneOTPTTL + time.Second)
	if _, err := r.svc.VerifyPhoneOTP(ctx, sent.OTPID, code, ""); !errors.Is(err, domain.ErrOTPInvalid) {
		t.Fatalf("expired: %v", err)
	}
	for _, id := range []string{"", "nope", "00000000-0000-4000-8000-000000000000"} {
		if _, err := r.svc.VerifyPhoneOTP(ctx, id, "123456", ""); !errors.Is(err, domain.ErrOTPInvalid) {
			t.Fatalf("id %q: %v", id, err)
		}
	}
}

func TestPhoneRegistrationRules(t *testing.T) {
	r := newPhoneRig(t)
	ctx := context.Background()
	register(t, r.svc, "taken@example.com")

	sent, _ := r.svc.RequestPhoneOTP(ctx, "081233445566", service.PhoneSignIn, "")
	res, err := r.svc.VerifyPhoneOTP(ctx, sent.OTPID, r.smsCode(t), "")
	if err != nil || res.Kind != service.PhoneKindRegistration || res.Phone != "+6281233445566" || res.ExpiresIn != 900 {
		t.Fatalf("verify: %+v %v", res, err)
	}
	tok := res.RegistrationToken

	var ve *domain.ValidationError
	if _, err := r.svc.RegisterPhone(ctx, service.RegisterPhoneInput{Token: tok, FullName: "Siti", Consent: false}); !errors.As(err, &ve) || ve.Fields["consent"] == "" {
		t.Fatalf("no consent: %v", err)
	}
	if _, err := r.svc.RegisterPhone(ctx, service.RegisterPhoneInput{Token: tok, FullName: " ", Consent: true}); !errors.As(err, &ve) || ve.Fields["full_name"] == "" {
		t.Fatalf("no name: %v", err)
	}
	// A taken e-mail does not burn the token.
	if _, err := r.svc.RegisterPhone(ctx, service.RegisterPhoneInput{Token: tok, FullName: "Siti", Email: "TAKEN@example.com", Consent: true}); !errors.Is(err, domain.ErrEmailTaken) {
		t.Fatalf("taken email: %v", err)
	}
	pair, err := r.svc.RegisterPhone(ctx, service.RegisterPhoneInput{Token: tok, FullName: "Siti", Email: "siti@example.com", Consent: true})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	p, _ := r.svc.VerifyAccessToken(pair.AccessToken)
	me, _ := r.svc.Me(ctx, p.UserID)
	if me.User.Email != "siti@example.com" || me.User.EmailVerified || !me.User.PhoneVerified {
		t.Fatalf("account: %+v", me.User)
	}
	// Single use, and junk is rejected the same way.
	for _, bad := range []string{tok, "reg_deadbeef", "x", ""} {
		if _, err := r.svc.RegisterPhone(ctx, service.RegisterPhoneInput{Token: bad, FullName: "Siti", Consent: true}); !errors.Is(err, domain.ErrRegistrationTokenInvalid) {
			t.Fatalf("token %q: %v", bad, err)
		}
	}
	// An account with an e-mail but no password cannot sign in with a password.
	if _, err := r.svc.Login(ctx, "siti@example.com", "anything-at-all"); !errors.Is(err, domain.ErrInvalidCredentials) {
		t.Fatalf("passwordless login: %v", err)
	}
	// ...but can set one without a current password, then use it.
	if err := r.svc.ChangePassword(ctx, p.UserID, p.SessionID, "", "a-brand-new-passphrase"); err != nil {
		t.Fatalf("set password: %v", err)
	}
	if _, err := r.svc.Login(ctx, "siti@example.com", "a-brand-new-passphrase"); err != nil {
		t.Fatalf("login with new password: %v", err)
	}
	// Once a password exists, the current one is required again.
	if err := r.svc.ChangePassword(ctx, p.UserID, p.SessionID, "", "another-new-passphrase"); !errors.Is(err, domain.ErrWrongPassword) {
		t.Fatalf("change without current: %v", err)
	}
}

func TestPhoneRegistrationReleasesUnverifiedHolder(t *testing.T) {
	r := newPhoneRig(t)
	ctx := context.Background()
	// An e-mail account typed this number into its profile and never verified it.
	old := r.signUp(t, "old@example.com")
	if _, err := r.svc.UpdateProfile(ctx, old, "Old", "081233445566"); err != nil {
		t.Fatal(err)
	}
	newID := r.phoneSignUp(t, "+62 812 3344 5566", "Real Owner")
	if newID == old {
		t.Fatal("sign-up reused the old account")
	}
	me, _ := r.svc.Me(ctx, old)
	if me.User.Phone != "" {
		t.Fatalf("old account kept the number: %q", me.User.Phone)
	}
}

func TestPhoneSignInKeepsTwoStepVerification(t *testing.T) {
	r := newPhoneRig(t)
	ctx := context.Background()
	p := r.signer(t, "twostep@example.com")
	uid := p.UserID
	if _, err := r.svc.UpdateProfile(ctx, uid, "Dua Langkah", "081233445566"); err != nil {
		t.Fatal(err)
	}
	if err := r.st.MarkPhoneVerified(ctx, uid, r.clk.now()); err != nil {
		t.Fatal(err)
	}
	r.enable(t, p)

	sent, err := r.svc.RequestPhoneOTP(ctx, "081233445566", service.PhoneSignIn, "")
	if err != nil {
		t.Fatal(err)
	}
	res, err := r.svc.VerifyPhoneOTP(ctx, sent.OTPID, r.smsCode(t), "")
	if err != nil || res.Kind != service.PhoneKindChallenge || res.Challenge == nil || res.Pair != nil {
		t.Fatalf("want a challenge and no tokens: %+v %v", res, err)
	}
}

func TestPhonePasswordReset(t *testing.T) {
	r := newPhoneRig(t)
	ctx := context.Background()
	uid := r.phoneSignUp(t, "081233445566", "Siti")
	if err := r.svc.ChangePassword(ctx, uid, "", "", "first-long-passphrase"); err != nil {
		t.Fatal(err)
	}
	// A fresh session (the password change above revoked the sign-up one) that the reset must revoke.
	r.clk.advance(2 * time.Minute)
	in, err := r.svc.RequestPhoneOTP(ctx, "081233445566", service.PhoneSignIn, "")
	if err != nil {
		t.Fatal(err)
	}
	if res, err := r.svc.VerifyPhoneOTP(ctx, in.OTPID, r.smsCode(t), ""); err != nil || res.Kind != service.PhoneKindSignedIn {
		t.Fatalf("sign in: %+v %v", res, err)
	}
	r.clk.advance(2 * time.Minute)

	sent, err := r.svc.RequestPhoneOTP(ctx, "0812 3344 5566", service.PhoneResetPwd, "")
	if err != nil {
		t.Fatal(err)
	}
	res, err := r.svc.VerifyPhoneOTP(ctx, sent.OTPID, r.smsCode(t), "")
	if err != nil || res.Kind != service.PhoneKindReset || res.ResetToken == "" || res.ExpiresIn != 600 {
		t.Fatalf("verify: %+v %v", res, err)
	}
	sessionsBefore := r.st.ActiveFamilies(uid)
	if err := r.svc.ResetPassword(ctx, res.ResetToken, "second-long-passphrase"); err != nil {
		t.Fatalf("reset: %v", err)
	}
	if got := r.st.ActiveFamilies(uid); got != 0 || sessionsBefore == 0 {
		t.Fatalf("sessions: %d before, %d after", sessionsBefore, got)
	}
	if err := r.svc.ResetPassword(ctx, res.ResetToken, "third-long-passphrase"); !errors.Is(err, domain.ErrResetTokenInvalid) {
		t.Fatalf("token reuse: %v", err)
	}
}

func TestPhoneResetNeedsAVerifiedPhone(t *testing.T) {
	r := newPhoneRig(t)
	ctx := context.Background()
	uid := r.signUp(t, "unverified@example.com")
	if _, err := r.svc.UpdateProfile(ctx, uid, "Belum", "081233445566"); err != nil {
		t.Fatal(err)
	}
	sent, err := r.svc.RequestPhoneOTP(ctx, "081233445566", service.PhoneResetPwd, "")
	if err != nil || len(r.sms.Messages()) != 0 {
		t.Fatalf("an unverified phone must not receive reset codes: %v, %d sms", err, len(r.sms.Messages()))
	}
	if _, err := r.svc.VerifyPhoneOTP(ctx, sent.OTPID, "123456", ""); !errors.Is(err, domain.ErrOTPInvalid) {
		t.Fatalf("verify: %v", err)
	}
}

func TestVerifyProfilePhone(t *testing.T) {
	r := newPhoneRig(t)
	ctx := context.Background()
	uid := r.signUp(t, "verify@example.com")
	other := r.signUp(t, "other@example.com")

	if _, err := r.svc.RequestPhoneOTP(ctx, "", service.PhoneVerifyNumber, uid); !errors.Is(err, domain.ErrPhoneMissing) {
		t.Fatalf("no phone: %v", err)
	}
	if _, err := r.svc.UpdateProfile(ctx, uid, "Verify", "081233445566"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.svc.RequestPhoneOTP(ctx, "", service.PhoneVerifyNumber, ""); !errors.Is(err, domain.ErrInvalidToken) {
		t.Fatalf("no bearer: %v", err)
	}
	sent, err := r.svc.RequestPhoneOTP(ctx, "", service.PhoneVerifyNumber, uid)
	if err != nil {
		t.Fatal(err)
	}
	if msgs := r.sms.Messages(); len(msgs) != 1 || msgs[0].To != "+6281233445566" {
		t.Fatalf("sms: %+v", msgs)
	}
	code := r.smsCode(t)
	if _, err := r.svc.VerifyPhoneOTP(ctx, sent.OTPID, code, ""); !errors.Is(err, domain.ErrInvalidToken) {
		t.Fatalf("verify without bearer: %v", err)
	}
	if _, err := r.svc.VerifyPhoneOTP(ctx, sent.OTPID, code, other); !errors.Is(err, domain.ErrOTPInvalid) {
		t.Fatalf("verify as someone else: %v", err)
	}
	res, err := r.svc.VerifyPhoneOTP(ctx, sent.OTPID, code, uid)
	if err != nil || res.Kind != service.PhoneKindVerified {
		t.Fatalf("verify: %+v %v", res, err)
	}
	if me, _ := r.svc.Me(ctx, uid); !me.User.PhoneVerified {
		t.Fatal("phone not marked verified")
	}
	if _, err := r.svc.RequestPhoneOTP(ctx, "", service.PhoneVerifyNumber, uid); !errors.Is(err, domain.ErrPhoneAlreadyVerified) {
		t.Fatalf("again: %v", err)
	}
	// Changing the number clears the verification.
	if _, err := r.svc.UpdateProfile(ctx, uid, "Verify", "081255550000"); err != nil {
		t.Fatal(err)
	}
	if me, _ := r.svc.Me(ctx, uid); me.User.PhoneVerified {
		t.Fatal("verification survived a phone change")
	}
}

func TestPhoneNeedsASMSProvider(t *testing.T) {
	r := newRig(t) // no SMS sender, like production today
	ctx := context.Background()
	if _, err := r.svc.RequestPhoneOTP(ctx, "081233445566", service.PhoneSignIn, ""); !errors.Is(err, domain.ErrSMSUnavailable) {
		t.Fatalf("request: %v", err)
	}
	if _, err := r.svc.VerifyPhoneOTP(ctx, "00000000-0000-4000-8000-000000000000", "1", ""); !errors.Is(err, domain.ErrSMSUnavailable) {
		t.Fatalf("verify: %v", err)
	}
	var ve *domain.ValidationError
	if _, err := newPhoneRig(t).svc.RequestPhoneOTP(ctx, "123", service.PhoneSignIn, ""); !errors.As(err, &ve) || ve.Fields["phone"] == "" {
		t.Fatalf("bad phone: %v", err)
	}
	if _, err := newPhoneRig(t).svc.RequestPhoneOTP(ctx, "081233445566", "bogus", ""); !errors.As(err, &ve) {
		t.Fatalf("bad purpose: %v", err)
	}
}

func TestUpdateAccountAvatarAndLocale(t *testing.T) {
	r := newPhoneRig(t)
	ctx := context.Background()
	uid := r.signUp(t, "avatar@example.com")
	file := "11111111-1111-4111-8111-111111111111"
	r.avatars.Owned[file] = uid

	me, err := r.svc.UpdateAccount(ctx, uid, service.AccountUpdate{FullName: "Avatar", AvatarSet: true, AvatarFileID: file, Locale: "en"})
	if err != nil {
		t.Fatal(err)
	}
	if me.User.AvatarFileID != file || me.AvatarURL != "https://files.test/"+file || me.User.Locale != "en" {
		t.Fatalf("me: %+v", me)
	}
	// Omitted fields keep their values.
	me, err = r.svc.UpdateAccount(ctx, uid, service.AccountUpdate{FullName: "Renamed"})
	if err != nil || me.User.AvatarFileID != file || me.User.Locale != "en" || me.User.FullName != "Renamed" {
		t.Fatalf("keep: %+v %v", me, err)
	}
	// Someone else's file, a malformed id and a bad locale change nothing.
	if _, err := r.svc.UpdateAccount(ctx, uid, service.AccountUpdate{FullName: "X", AvatarSet: true, AvatarFileID: "22222222-2222-4222-8222-222222222222"}); !errors.Is(err, domain.ErrFileNotFound) {
		t.Fatalf("foreign file: %v", err)
	}
	var ve *domain.ValidationError
	if _, err := r.svc.UpdateAccount(ctx, uid, service.AccountUpdate{FullName: "X", AvatarSet: true, AvatarFileID: "nope"}); !errors.As(err, &ve) {
		t.Fatalf("bad id: %v", err)
	}
	if _, err := r.svc.UpdateAccount(ctx, uid, service.AccountUpdate{FullName: "X", Locale: "fr"}); !errors.As(err, &ve) {
		t.Fatalf("bad locale: %v", err)
	}
	if me, _ := r.svc.Me(ctx, uid); me.User.FullName != "Renamed" {
		t.Fatalf("a rejected update changed the name to %q", me.User.FullName)
	}
	// null removes the avatar.
	me, err = r.svc.UpdateAccount(ctx, uid, service.AccountUpdate{FullName: "Renamed", AvatarSet: true})
	if err != nil || me.User.AvatarFileID != "" || me.AvatarURL != "" {
		t.Fatalf("remove: %+v %v", me, err)
	}
}
