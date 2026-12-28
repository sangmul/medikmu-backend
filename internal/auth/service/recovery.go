package service

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/mail"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/auth/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/mailer"
)

// OTP and reset rules (see docs/security-compliance.md).
const (
	OTPTTL         = 10 * time.Minute
	ResendCooldown = 60 * time.Second
	otpHourlyMax   = 5
	maxOTPAttempts = 5
	ResetTokenTTL  = 10 * time.Minute
	resetPrefix    = "rst_"
)

// OTPSent is returned when a code was (or appears to have been) sent.
type OTPSent struct {
	Message            string
	ResendAfterSeconds int
}

// VerifyInput is a code check. UserID is set for the authenticated purposes.
type VerifyInput struct {
	Purpose string
	Email   string // password_reset only
	Code    string
	UserID  string
}

// VerifyResult is what a successful code check yields; fields depend on the purpose.
type VerifyResult struct {
	Purpose       string
	ResetToken    string // password_reset
	ExpiresIn     int    // seconds the reset token is valid
	EmailVerified bool
	Email         string // email_change: the new address
}

// ForgotPassword sends a reset code if the e-mail is registered. It returns the same result either way:
// a code row is stored for unknown e-mails too (never sent), so the hourly limit and timing do not reveal
// whether an account exists.
func (s *Service) ForgotPassword(ctx context.Context, email string) (OTPSent, error) {
	email = normalizeEmail(email)
	if a, err := mail.ParseAddress(email); err != nil || a.Address != email {
		return OTPSent{}, &domain.ValidationError{Fields: map[string]string{"email": "format email tidak valid"}}
	}
	sent := OTPSent{Message: "Jika email terdaftar, kode verifikasi telah dikirim.", ResendAfterSeconds: int(ResendCooldown.Seconds())}
	now := s.now()

	n, err := s.store.CountOTPsSince(ctx, domain.PurposePasswordReset, email, now.Add(-time.Hour))
	if err != nil {
		return OTPSent{}, err
	}
	if n >= otpHourlyMax {
		return OTPSent{}, &domain.RateLimitError{Code: "too_many_requests", RetryAfter: OTPTTL}
	}
	if err := s.ipLimit(ctx, now); err != nil {
		return OTPSent{}, err
	}
	if last, err := s.store.LastOTPAt(ctx, domain.PurposePasswordReset, email); err != nil {
		return OTPSent{}, err
	} else if now.Sub(last) < ResendCooldown {
		return sent, nil // too soon: keep the existing code, answer as usual
	}

	user, err := s.store.UserByEmail(ctx, email)
	userID := ""
	switch {
	case err == nil:
		userID = user.ID
	case !errors.Is(err, domain.ErrNotFound):
		return OTPSent{}, err
	}
	code, err := s.createOTP(ctx, domain.OTP{UserID: userID, Purpose: domain.PurposePasswordReset, Target: email}, OTPTTL)
	if err != nil {
		return OTPSent{}, err
	}
	if userID != "" {
		s.send(mailer.Message{To: email, Subject: "Kode reset kata sandi Medikmu",
			Body: fmt.Sprintf("Kode verifikasi Anda: %s\n\nKode berlaku 10 menit. Jika Anda tidak meminta reset kata sandi, abaikan email ini.", code)})
	}
	return sent, nil
}

// VerifyOTP checks a code. Five wrong tries burn it. Password reset returns a single-use reset token.
func (s *Service) VerifyOTP(ctx context.Context, in VerifyInput) (VerifyResult, error) {
	now := s.now()
	var (
		o   domain.OTP
		err error
	)
	switch in.Purpose {
	case domain.PurposePasswordReset:
		email := normalizeEmail(in.Email)
		if email == "" {
			return VerifyResult{}, &domain.ValidationError{Fields: map[string]string{"email": "email wajib diisi"}}
		}
		o, err = s.store.ActiveOTPByTarget(ctx, in.Purpose, email)
	case domain.PurposeEmailVerification, domain.PurposeEmailChange:
		if in.UserID == "" {
			return VerifyResult{}, domain.ErrForbidden
		}
		o, err = s.store.ActiveOTPByUser(ctx, in.UserID, in.Purpose)
	default:
		return VerifyResult{}, &domain.ValidationError{Fields: map[string]string{"purpose": "tujuan tidak dikenal"}}
	}
	if errors.Is(err, domain.ErrNotFound) {
		return VerifyResult{}, domain.ErrOTPInvalid
	}
	if err != nil {
		return VerifyResult{}, err
	}
	if !now.Before(o.ExpiresAt) {
		if _, err := s.store.ConsumeOTP(ctx, o.ID, now); err != nil {
			return VerifyResult{}, err
		}
		return VerifyResult{}, domain.ErrOTPExpired
	}
	if o.Attempts >= maxOTPAttempts {
		return VerifyResult{}, domain.ErrOTPAttemptsExceeded
	}
	if !hmac.Equal([]byte(o.CodeHash), []byte(s.otpHash(o.Purpose, o.Target, strings.TrimSpace(in.Code)))) {
		n, err := s.store.AddOTPAttempt(ctx, o.ID)
		if err != nil {
			return VerifyResult{}, err
		}
		if n >= maxOTPAttempts {
			if _, err := s.store.ConsumeOTP(ctx, o.ID, now); err != nil {
				return VerifyResult{}, err
			}
			return VerifyResult{}, domain.ErrOTPAttemptsExceeded
		}
		return VerifyResult{}, domain.ErrOTPInvalid
	}
	if won, err := s.store.ConsumeOTP(ctx, o.ID, now); err != nil {
		return VerifyResult{}, err
	} else if !won {
		return VerifyResult{}, domain.ErrOTPInvalid // lost a race with another verify of the same code
	}

	switch o.Purpose {
	case domain.PurposePasswordReset:
		if o.UserID == "" {
			return VerifyResult{}, domain.ErrOTPInvalid // code row for an unregistered e-mail
		}
		token, err := s.issueResetToken(ctx, o.UserID, now)
		if err != nil {
			return VerifyResult{}, err
		}
		return VerifyResult{Purpose: o.Purpose, ResetToken: token, ExpiresIn: int(ResetTokenTTL.Seconds())}, nil

	case domain.PurposeEmailVerification:
		user, err := s.store.UserByID(ctx, o.UserID)
		if err != nil {
			return VerifyResult{}, err
		}
		if user.Email != o.Target {
			return VerifyResult{}, domain.ErrOTPInvalid // the e-mail changed since the code was sent
		}
		if err := s.store.MarkEmailVerified(ctx, o.UserID, now); err != nil {
			return VerifyResult{}, err
		}
		return VerifyResult{Purpose: o.Purpose, EmailVerified: true}, nil

	default: // email_change
		if err := s.store.ChangeEmail(ctx, o.UserID, o.Target, now); err != nil {
			return VerifyResult{}, err
		}
		s.event(ctx, o.UserID, emailHash(o.Target), domain.EventEmailChanged)
		return VerifyResult{Purpose: o.Purpose, EmailVerified: true, Email: o.Target}, nil
	}
}

// issueResetToken stores a single-use reset token for the user and returns it (shown once).
func (s *Service) issueResetToken(ctx context.Context, userID string, now time.Time) (string, error) {
	token, err := randomHex(32)
	if err != nil {
		return "", err
	}
	token = resetPrefix + token
	if _, err := s.store.CreateOTP(ctx, domain.OTP{
		UserID: userID, Purpose: domain.PurposeResetToken, Target: hashToken(token),
		CodeHash: "-", ExpiresAt: now.Add(ResetTokenTTL),
	}, now); err != nil {
		return "", err
	}
	return token, nil
}

// ResetPassword sets a new password using the token from VerifyOTP, and revokes every session.
func (s *Service) ResetPassword(ctx context.Context, token, newPassword string) error {
	now := s.now()
	if !strings.HasPrefix(token, resetPrefix) {
		return domain.ErrResetTokenInvalid
	}
	o, err := s.store.ActiveOTPByTarget(ctx, domain.PurposeResetToken, hashToken(token))
	if errors.Is(err, domain.ErrNotFound) || (err == nil && !now.Before(o.ExpiresAt)) {
		return domain.ErrResetTokenInvalid
	}
	if err != nil {
		return err
	}
	user, err := s.store.UserByID(ctx, o.UserID)
	if err != nil {
		return err
	}
	if ve := checkNewPassword(newPassword, user.Email, ""); ve != nil {
		return ve // the token is kept, so a typo does not force a new code
	}
	hash, err := hashPassword(newPassword)
	if err != nil {
		return err
	}
	if won, err := s.store.ConsumeOTP(ctx, o.ID, now); err != nil {
		return err
	} else if !won {
		return domain.ErrResetTokenInvalid
	}
	if err := s.store.SetPassword(ctx, user.ID, hash); err != nil {
		return err
	}
	if err := s.store.RevokeUserSessions(ctx, user.ID, "", now); err != nil {
		return err
	}
	if err := s.store.ResetThrottle(ctx, accountKey(user)); err != nil {
		return err
	}
	s.event(ctx, user.ID, accountKey(user), domain.EventPasswordReset)
	return nil
}

// ChangePassword replaces the password. Every session except sessionID (the caller's own) is revoked.
// A wrong current password counts toward login throttling.
func (s *Service) ChangePassword(ctx context.Context, userID, sessionID, current, newPassword string) error {
	user, err := s.store.UserByID(ctx, userID)
	if err != nil {
		return err
	}
	if user.PasswordHash != "" { // an account created by phone has no password to re-check yet
		if user, err = s.recheckPassword(ctx, userID, current); err != nil {
			return err
		}
	}
	if ve := checkNewPassword(newPassword, user.Email, current); ve != nil {
		return ve
	}
	hash, err := hashPassword(newPassword)
	if err != nil {
		return err
	}
	now := s.now()
	if err := s.store.SetPassword(ctx, userID, hash); err != nil {
		return err
	}
	if err := s.store.RevokeUserSessions(ctx, userID, sessionID, now); err != nil {
		return err
	}
	s.event(ctx, userID, accountKey(user), domain.EventPasswordChange)
	return nil
}

// VerifyPassword checks the caller's account password without creating a session (the web idle auto-lock). It shares
// the login failure counters (recheckPassword), so wrong guesses lock the account exactly as at sign-in and cannot be
// used to brute force it. Both outcomes are audited with IDs only: the password is never recorded.
func (s *Service) VerifyPassword(ctx context.Context, who authctx.Principal, password string) error {
	if who.UserID == "" {
		return domain.ErrForbidden
	}
	if _, err := s.recheckPassword(ctx, who.UserID, password); err != nil {
		if errors.Is(err, domain.ErrWrongPassword) {
			if aerr := s.record(ctx, who, "auth.password.verify", "user", who.UserID, map[string]any{"result": "failed"}); aerr != nil {
				return fmt.Errorf("audit auth.password.verify: %w", aerr)
			}
			return domain.ErrPasswordInvalid
		}
		return err
	}
	if err := s.record(ctx, who, "auth.password.verify", "user", who.UserID, map[string]any{"result": "ok"}); err != nil {
		return fmt.Errorf("audit auth.password.verify: %w", err)
	}
	return nil
}

// SendEmailVerification e-mails a code to the caller's current address.
func (s *Service) SendEmailVerification(ctx context.Context, userID string) (OTPSent, error) {
	user, err := s.store.UserByID(ctx, userID)
	if err != nil {
		return OTPSent{}, err
	}
	if user.EmailVerified {
		return OTPSent{}, domain.ErrEmailAlreadyVerified
	}
	if err := s.guardResend(ctx, domain.PurposeEmailVerification, user.Email); err != nil {
		return OTPSent{}, err
	}
	code, err := s.createOTP(ctx, domain.OTP{UserID: userID, Purpose: domain.PurposeEmailVerification, Target: user.Email}, OTPTTL)
	if err != nil {
		return OTPSent{}, err
	}
	s.send(mailer.Message{To: user.Email, Subject: "Kode verifikasi email Medikmu",
		Body: fmt.Sprintf("Kode verifikasi Anda: %s\n\nKode berlaku 10 menit.", code)})
	return OTPSent{Message: "Kode verifikasi telah dikirim ke " + maskEmail(user.Email) + ".", ResendAfterSeconds: int(ResendCooldown.Seconds())}, nil
}

// RequestEmailChange sends a code to newEmail; the address changes only after VerifyOTP (email_change).
// The old address gets a notice.
func (s *Service) RequestEmailChange(ctx context.Context, userID, newEmail, password string) (OTPSent, error) {
	newEmail = normalizeEmail(newEmail)
	if a, err := mail.ParseAddress(newEmail); err != nil || a.Address != newEmail {
		return OTPSent{}, &domain.ValidationError{Fields: map[string]string{"new_email": "format email tidak valid"}}
	}
	user, err := s.recheckPassword(ctx, userID, password)
	if err != nil {
		return OTPSent{}, err
	}
	if newEmail == user.Email {
		return OTPSent{}, &domain.ValidationError{Fields: map[string]string{"new_email": "email baru harus berbeda dari email saat ini"}}
	}
	if _, err := s.store.UserByEmail(ctx, newEmail); err == nil {
		return OTPSent{}, domain.ErrEmailTaken
	} else if !errors.Is(err, domain.ErrNotFound) {
		return OTPSent{}, err
	}
	if err := s.guardResend(ctx, domain.PurposeEmailChange, newEmail); err != nil {
		return OTPSent{}, err
	}
	code, err := s.createOTP(ctx, domain.OTP{UserID: userID, Purpose: domain.PurposeEmailChange, Target: newEmail}, OTPTTL)
	if err != nil {
		return OTPSent{}, err
	}
	s.send(mailer.Message{To: newEmail, Subject: "Konfirmasi email baru Medikmu",
		Body: fmt.Sprintf("Kode verifikasi Anda: %s\n\nKode berlaku 10 menit.", code)})
	s.send(mailer.Message{To: user.Email, Subject: "Permintaan penggantian email Medikmu",
		Body: "Ada permintaan mengganti email akun Anda. Jika bukan Anda, segera ganti kata sandi."})
	return OTPSent{Message: "Kode dikirim ke email baru.", ResendAfterSeconds: int(ResendCooldown.Seconds())}, nil
}

// recheckPassword verifies the caller's current password, counting failures toward login throttling.
func (s *Service) recheckPassword(ctx context.Context, userID, password string) (domain.User, error) {
	user, err := s.store.UserByID(ctx, userID)
	if err != nil {
		return domain.User{}, err
	}
	key := accountKey(user)
	now := s.now()
	if until, err := s.store.Throttle(ctx, key); err != nil {
		return domain.User{}, err
	} else if until.After(now) {
		return domain.User{}, &domain.RateLimitError{Code: "too_many_attempts", RetryAfter: until.Sub(now)}
	}
	if ok, err := verifyPassword(password, user.PasswordHash); err != nil || !ok {
		if _, err := s.store.RecordLoginFailure(ctx, key, now); err != nil {
			return domain.User{}, err
		}
		s.event(ctx, userID, key, domain.EventSignInFailed)
		return domain.User{}, domain.ErrWrongPassword
	}
	return user, nil
}

// guardResend enforces the resend cooldown and the hourly cap for authenticated code requests.
func (s *Service) guardResend(ctx context.Context, purpose, target string) error {
	now := s.now()
	last, err := s.store.LastOTPAt(ctx, purpose, target)
	if err != nil {
		return err
	}
	if wait := ResendCooldown - now.Sub(last); wait > 0 {
		return &domain.RateLimitError{Code: "too_many_requests", RetryAfter: wait}
	}
	n, err := s.store.CountOTPsSince(ctx, purpose, target, now.Add(-time.Hour))
	if err != nil {
		return err
	}
	if n >= otpHourlyMax {
		return &domain.RateLimitError{Code: "too_many_requests", RetryAfter: OTPTTL}
	}
	return nil
}

// createOTP stores a fresh 6-digit code (keyed hash only) and returns the plaintext for the e-mail.
func (s *Service) createOTP(ctx context.Context, o domain.OTP, ttl time.Duration) (string, error) {
	code, _, err := s.createOTPRow(ctx, o, ttl)
	return code, err
}

// createOTPRow is createOTP that also returns the stored row (its ID is the otp_id of phone codes). The requester's
// IP is recorded for the per-IP hourly limit.
func (s *Service) createOTPRow(ctx context.Context, o domain.OTP, ttl time.Duration) (string, domain.OTP, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return "", domain.OTP{}, fmt.Errorf("generate otp: %w", err)
	}
	code := fmt.Sprintf("%06d", n.Int64())
	now := s.now()
	o.CodeHash, o.ExpiresAt = s.otpHash(o.Purpose, o.Target, code), now.Add(ttl)
	if o.IP == "" {
		o.IP = domain.ClientFrom(ctx).IP
	}
	row, err := s.store.CreateOTP(ctx, o, now)
	if err != nil {
		return "", domain.OTP{}, err
	}
	return code, row, nil
}

func (s *Service) otpHash(purpose, target, code string) string {
	m := hmac.New(sha256.New, s.otpKey)
	m.Write([]byte(purpose + "\x00" + target + "\x00" + code))
	return hex.EncodeToString(m.Sum(nil))
}

// send delivers a message without blocking the request (unless MailSync). Failures are logged without
// the recipient or body.
func (s *Service) send(m mailer.Message) {
	deliver := func(ctx context.Context) {
		if err := s.cfg.Mailer.Send(ctx, m); err != nil {
			slog.Warn("send mail failed", "subject", m.Subject, "error", err)
		}
	}
	if s.cfg.MailSync {
		deliver(context.Background())
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		deliver(ctx)
	}()
}

// event records an auth event. A failure to record is logged, not returned: auditing must not block sign-in.
func (s *Service) event(ctx context.Context, userID, keyHash, kind string) {
	c := domain.ClientFrom(ctx)
	err := s.store.InsertAuthEvent(ctx, domain.AuthEvent{
		UserID: userID, EmailHash: keyHash, Kind: kind, IP: c.IP, UserAgent: c.UserAgent, At: s.now(),
	})
	if err != nil {
		slog.Error("record auth event failed", "kind", kind, "error", err)
	}
}

// checkNewPassword applies the password policy: 12-128 characters, not the e-mail local part, and different
// from the current password when one is given.
func checkNewPassword(pw, email, current string) *domain.ValidationError {
	msg := ""
	local, _, _ := strings.Cut(strings.ToLower(email), "@")
	switch n := utf8.RuneCountInString(pw); {
	case n < 12 || n > 128:
		msg = "kata sandi harus 12-128 karakter"
	case len(local) >= 4 && strings.Contains(strings.ToLower(pw), local):
		msg = "kata sandi tidak boleh mengandung bagian depan email"
	case current != "" && subtle.ConstantTimeCompare([]byte(pw), []byte(current)) == 1:
		msg = "kata sandi baru harus berbeda dari yang lama"
	}
	if msg == "" {
		return nil
	}
	return &domain.ValidationError{Fields: map[string]string{"new_password": msg}, Code: "weak_password"}
}

func emailHash(email string) string {
	sum := sha256.Sum256([]byte(normalizeEmail(email)))
	return hex.EncodeToString(sum[:])
}

// maskEmail turns anindya@mail.com into an***@mail.com.
func maskEmail(e string) string {
	local, domainPart, ok := strings.Cut(e, "@")
	if !ok {
		return "***"
	}
	r := []rune(local)
	return string(r[:min(2, len(r))]) + "***@" + domainPart
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("random: %w", err)
	}
	return hex.EncodeToString(b), nil
}
