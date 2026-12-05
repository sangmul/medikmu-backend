package service

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/auth/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// Notifier tells a user about a security-relevant change of their account (the notifications module implements it
// through an adapter in cmd/api). A failure is logged, never returned.
type Notifier interface {
	SecurityChanged(ctx context.Context, userID, facilityID, reason string) error
}

var errNoTwoFactorStore = errors.New("auth: the store does not implement domain.TwoFactorStore")

// LoginInput is a password sign-in. DeviceToken comes from an earlier "remember this device".
type LoginInput struct{ Email, Password, DeviceToken string }

// Challenge asks the client for the second step.
type Challenge struct {
	Token     string
	ExpiresIn int
	Methods   []string
}

// SignInResult holds tokens, or a Challenge when two-step verification is on and the device is not remembered.
type SignInResult struct {
	Pair      *domain.TokenPair
	Challenge *Challenge
}

// TwoFactorSetup is returned once by SetupTwoFactor.
type TwoFactorSetup struct {
	Secret, URI string
	ExpiresIn   int
}

// TwoFactorStatus is the read-only status of two-step verification.
type TwoFactorStatus struct {
	Enabled              bool
	EnabledAt            *time.Time
	BackupCodesRemaining int
}

func (s *Service) notify(ctx context.Context, who authctx.Principal, reason string) {
	if s.cfg.Notifier == nil {
		return
	}
	if err := s.cfg.Notifier.SecurityChanged(ctx, who.UserID, who.FacilityID, reason); err != nil {
		slog.Error("security notification failed", "reason", reason, "error", err)
	}
}

// throttled returns a RateLimitError while the account is locked by failed attempts.
func (s *Service) throttled(ctx context.Context, key string) error {
	until, err := s.store.Throttle(ctx, key)
	if err != nil {
		return err
	}
	if now := s.now(); until.After(now) {
		return &domain.RateLimitError{Code: "too_many_attempts", RetryAfter: until.Sub(now)}
	}
	return nil
}

// codeFailed counts a wrong second-factor code against the account, like a wrong password.
func (s *Service) codeFailed(ctx context.Context, userID, key string) error {
	if _, err := s.store.RecordLoginFailure(ctx, key, s.now()); err != nil {
		return err
	}
	s.event(ctx, userID, key, domain.EventSignInFailed)
	return domain.ErrOTPInvalid
}

// checkSecondFactor verifies an authenticator code (each 30 s step works once) or a backup code (works once).
func (s *Service) checkSecondFactor(ctx context.Context, userID string, rec domain.TOTPRecord, code string) (bool, error) {
	code = strings.TrimSpace(code)
	if isSixDigits(code) {
		secret, err := openSecret(s.totpKey, rec.Secret, userID)
		if err != nil {
			return false, err
		}
		step, ok := matchTOTP(secret, code, s.now().Unix())
		if !ok {
			return false, nil
		}
		return s.tf.UseTOTPStep(ctx, userID, step)
	}
	norm, ok := normalizeBackupCode(code)
	if !ok {
		return false, nil
	}
	return s.tf.ConsumeBackupCode(ctx, userID, s.otpHash("backup_code", userID, norm))
}

func (s *Service) newBackupCodes(userID string) (codes, hashes []string, err error) {
	for range domain.BackupCodeCount {
		c, err := newBackupCode()
		if err != nil {
			return nil, nil, err
		}
		norm, _ := normalizeBackupCode(c)
		codes, hashes = append(codes, c), append(hashes, s.otpHash("backup_code", userID, norm))
	}
	return codes, hashes, nil
}

// activeTOTP returns the user's enabled authenticator, or ErrTwoStepNotEnabled.
func (s *Service) activeTOTP(ctx context.Context, userID string) (domain.TOTPRecord, error) {
	rec, err := s.tf.TOTP(ctx, userID)
	if errors.Is(err, domain.ErrNotFound) || (err == nil && rec.Pending) {
		return domain.TOTPRecord{}, domain.ErrTwoStepNotEnabled
	}
	return rec, err
}

// SetupTwoFactor starts enrollment: a pending secret that lives 10 minutes. Needs the password.
func (s *Service) SetupTwoFactor(ctx context.Context, who authctx.Principal, password string) (TwoFactorSetup, error) {
	if s.tf == nil {
		return TwoFactorSetup{}, errNoTwoFactorStore
	}
	if !isStaff(who) {
		return TwoFactorSetup{}, domain.ErrForbidden
	}
	user, err := s.recheckPassword(ctx, who.UserID, password)
	if err != nil {
		return TwoFactorSetup{}, err
	}
	if rec, err := s.tf.TOTP(ctx, who.UserID); err == nil && !rec.Pending {
		return TwoFactorSetup{}, domain.ErrTwoStepAlreadyEnabled
	} else if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return TwoFactorSetup{}, err
	}
	secret, err := newTOTPSecret()
	if err != nil {
		return TwoFactorSetup{}, err
	}
	sealed, err := sealSecret(s.totpKey, secret, who.UserID)
	if err != nil {
		return TwoFactorSetup{}, err
	}
	if err := s.tf.SaveTOTPSetup(ctx, who.UserID, sealed, s.now()); err != nil {
		return TwoFactorSetup{}, err
	}
	return TwoFactorSetup{Secret: b32.EncodeToString(secret), URI: otpauthURI(user.Email, secret), ExpiresIn: int(domain.TOTPSetupTTL.Seconds())}, nil
}

// EnableTwoFactor confirms the authenticator with a code and returns the backup codes (once). The other sessions are
// signed out.
func (s *Service) EnableTwoFactor(ctx context.Context, who authctx.Principal, code string) ([]string, error) {
	if s.tf == nil {
		return nil, errNoTwoFactorStore
	}
	if !isStaff(who) {
		return nil, domain.ErrForbidden
	}
	user, err := s.store.UserByID(ctx, who.UserID)
	if err != nil {
		return nil, err
	}
	key := emailHash(user.Email)
	if err := s.throttled(ctx, key); err != nil {
		return nil, err
	}
	now := s.now()
	rec, err := s.tf.TOTP(ctx, who.UserID)
	if errors.Is(err, domain.ErrNotFound) || (err == nil && (!rec.Pending || now.After(rec.CreatedAt.Add(domain.TOTPSetupTTL)))) {
		return nil, domain.ErrTwoStepSetupMissing
	}
	if err != nil {
		return nil, err
	}
	secret, err := openSecret(s.totpKey, rec.Secret, who.UserID)
	if err != nil {
		return nil, err
	}
	code = strings.TrimSpace(code)
	step, ok := matchTOTP(secret, code, now.Unix())
	if !isSixDigits(code) || !ok {
		return nil, s.codeFailed(ctx, who.UserID, key)
	}
	codes, hashes, err := s.newBackupCodes(who.UserID)
	if err != nil {
		return nil, err
	}
	done, err := s.tf.EnableTOTP(ctx, who.UserID, step, hashes, now)
	if err != nil {
		return nil, err
	}
	if !done {
		return nil, domain.ErrTwoStepSetupMissing
	}
	if err := s.store.RevokeUserSessions(ctx, who.UserID, who.SessionID, now); err != nil {
		return nil, err
	}
	s.event(ctx, who.UserID, key, domain.EventTwoFactorEnabled)
	s.notify(ctx, who, "two_factor_enabled")
	if err := s.record(ctx, who, "two_factor.enable", "user", who.UserID, nil); err != nil {
		return nil, err
	}
	return codes, nil
}

// TwoFactorStatus returns the status. Any staff role.
func (s *Service) TwoFactorStatus(ctx context.Context, who authctx.Principal) (TwoFactorStatus, error) {
	if s.tf == nil {
		return TwoFactorStatus{}, errNoTwoFactorStore
	}
	if !isStaff(who) {
		return TwoFactorStatus{}, domain.ErrForbidden
	}
	rec, err := s.activeTOTP(ctx, who.UserID)
	if errors.Is(err, domain.ErrTwoStepNotEnabled) {
		return TwoFactorStatus{}, nil
	}
	if err != nil {
		return TwoFactorStatus{}, err
	}
	n, err := s.tf.BackupCodesRemaining(ctx, who.UserID)
	if err != nil {
		return TwoFactorStatus{}, err
	}
	return TwoFactorStatus{Enabled: true, EnabledAt: rec.EnabledAt, BackupCodesRemaining: n}, nil
}

// RegenerateBackupCodes replaces the backup codes. Needs the password.
func (s *Service) RegenerateBackupCodes(ctx context.Context, who authctx.Principal, password string) ([]string, error) {
	if s.tf == nil {
		return nil, errNoTwoFactorStore
	}
	if !isStaff(who) {
		return nil, domain.ErrForbidden
	}
	if _, err := s.recheckPassword(ctx, who.UserID, password); err != nil {
		return nil, err
	}
	if _, err := s.activeTOTP(ctx, who.UserID); err != nil {
		return nil, err
	}
	codes, hashes, err := s.newBackupCodes(who.UserID)
	if err != nil {
		return nil, err
	}
	if err := s.tf.ReplaceBackupCodes(ctx, who.UserID, hashes); err != nil {
		return nil, err
	}
	if err := s.record(ctx, who, "two_factor.backup_codes", "user", who.UserID, nil); err != nil {
		return nil, err
	}
	return codes, nil
}

// DisableTwoFactor turns it off. Needs the password and a current code (a backup code works too). The other sessions
// and remembered devices are signed out.
func (s *Service) DisableTwoFactor(ctx context.Context, who authctx.Principal, password, code string) error {
	if s.tf == nil {
		return errNoTwoFactorStore
	}
	if !isStaff(who) {
		return domain.ErrForbidden
	}
	user, err := s.recheckPassword(ctx, who.UserID, password)
	if err != nil {
		return err
	}
	rec, err := s.activeTOTP(ctx, who.UserID)
	if err != nil {
		return err
	}
	key := emailHash(user.Email)
	ok, err := s.checkSecondFactor(ctx, who.UserID, rec, code)
	if err != nil {
		return err
	}
	if !ok {
		return s.codeFailed(ctx, who.UserID, key)
	}
	if err := s.tf.DisableTOTP(ctx, who.UserID); err != nil {
		return err
	}
	if err := s.store.RevokeUserSessions(ctx, who.UserID, who.SessionID, s.now()); err != nil {
		return err
	}
	s.event(ctx, who.UserID, key, domain.EventTwoFactorDisabled)
	s.notify(ctx, who, "two_factor_disabled")
	return s.record(ctx, who, "two_factor.disable", "user", who.UserID, nil)
}

// needsSecondStep reports whether a sign-in of this user must pass the second step.
func (s *Service) needsSecondStep(ctx context.Context, userID, deviceToken string) (bool, error) {
	if s.tf == nil {
		return false, nil
	}
	if _, err := s.activeTOTP(ctx, userID); errors.Is(err, domain.ErrTwoStepNotEnabled) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	if deviceToken != "" {
		trusted, err := s.tf.IsTrustedDevice(ctx, userID, hashToken(deviceToken), s.now())
		if err != nil {
			return false, err
		}
		return !trusted, nil
	}
	return true, nil
}

func (s *Service) newChallenge(ctx context.Context, userID string) (*Challenge, error) {
	tok, err := randomToken("chl_")
	if err != nil {
		return nil, err
	}
	if err := s.tf.CreateChallenge(ctx, userID, hashToken(tok), s.now().Add(domain.ChallengeTTL)); err != nil {
		return nil, err
	}
	return &Challenge{Token: tok, ExpiresIn: int(domain.ChallengeTTL.Seconds()), Methods: []string{domain.TwoFactorMethodApp, "backup_code"}}, nil
}

// LoginTwoFactorInput is the second step of a sign-in.
type LoginTwoFactorInput struct {
	ChallengeToken, Code string
	RememberDevice       bool
}

// LoginTwoFactor completes a sign-in with an authenticator or backup code. Wrong codes count toward the account's
// login throttling and toward the challenge's own limit of 5.
func (s *Service) LoginTwoFactor(ctx context.Context, in LoginTwoFactorInput) (domain.TokenPair, string, error) {
	if s.tf == nil {
		return domain.TokenPair{}, "", errNoTwoFactorStore
	}
	hash := hashToken(in.ChallengeToken)
	ch, err := s.tf.ChallengeByHash(ctx, hash, s.now())
	if err != nil {
		return domain.TokenPair{}, "", err
	}
	user, err := s.store.UserByID(ctx, ch.UserID)
	if err != nil {
		return domain.TokenPair{}, "", err
	}
	key := emailHash(user.Email)
	if err := s.throttled(ctx, key); err != nil {
		return domain.TokenPair{}, "", err
	}
	if ch.Attempts >= domain.ChallengeMaxTries {
		return domain.TokenPair{}, "", domain.ErrChallengeExpired
	}
	rec, err := s.activeTOTP(ctx, user.ID)
	if err != nil {
		return domain.TokenPair{}, "", domain.ErrChallengeExpired // disabled in the meantime
	}
	if _, err := s.tf.AddChallengeAttempt(ctx, hash); err != nil {
		return domain.TokenPair{}, "", err
	}
	ok, err := s.checkSecondFactor(ctx, user.ID, rec, in.Code)
	if err != nil {
		return domain.TokenPair{}, "", err
	}
	if !ok {
		return domain.TokenPair{}, "", s.codeFailed(ctx, user.ID, key)
	}
	if used, err := s.tf.ConsumeChallenge(ctx, hash, s.now()); err != nil {
		return domain.TokenPair{}, "", err
	} else if !used {
		return domain.TokenPair{}, "", domain.ErrChallengeExpired
	}
	pair, err := s.completeSignIn(ctx, user, key)
	if err != nil {
		return domain.TokenPair{}, "", err
	}
	device := ""
	if in.RememberDevice {
		if device, err = randomToken("dvc_"); err != nil {
			return domain.TokenPair{}, "", err
		}
		if err := s.tf.CreateTrustedDevice(ctx, user.ID, hashToken(device), s.now().Add(domain.TrustedDeviceTTL)); err != nil {
			return domain.TokenPair{}, "", err
		}
	}
	return pair, device, nil
}
