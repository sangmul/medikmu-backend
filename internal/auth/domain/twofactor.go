package domain

import (
	"context"
	"errors"
	"time"
)

// Two-step verification rules.
const (
	TOTPSetupTTL       = 10 * time.Minute
	ChallengeTTL       = 5 * time.Minute
	ChallengeMaxTries  = 5
	TrustedDeviceTTL   = 30 * 24 * time.Hour
	BackupCodeCount    = 10
	TwoFactorMethodApp = "authenticator"
)

// Errors of two-step verification.
var (
	ErrTwoStepAlreadyEnabled = errors.New("two-step verification is already enabled")
	ErrTwoStepSetupMissing   = errors.New("no pending two-step setup")
	ErrTwoStepNotEnabled     = errors.New("two-step verification is not enabled")
	ErrChallengeExpired      = errors.New("sign-in challenge is invalid or expired")
	// ErrTwoFactorRequired is returned by the password-only Login for an account that needs a second step.
	ErrTwoFactorRequired = errors.New("two-step verification required")
)

// TOTPRecord is a user's authenticator. Secret is the encrypted form.
type TOTPRecord struct {
	Secret       []byte
	Pending      bool
	CreatedAt    time.Time
	EnabledAt    *time.Time
	LastUsedStep int64
}

// Challenge is the second step of a sign-in.
type Challenge struct {
	UserID   string
	Attempts int
}

// TwoFactorStore is the persistence port for two-step verification, implemented next to Store.
type TwoFactorStore interface {
	// SaveTOTPSetup stores a pending secret, replacing an earlier pending one. ErrTwoStepAlreadyEnabled when active.
	SaveTOTPSetup(ctx context.Context, userID string, secret []byte, at time.Time) error
	// TOTP returns the user's record. ErrNotFound if none.
	TOTP(ctx context.Context, userID string) (TOTPRecord, error)
	// EnableTOTP activates the pending secret, remembers the used step and replaces the backup codes. false when no
	// pending secret exists (or it was enabled by a parallel call).
	EnableTOTP(ctx context.Context, userID string, step int64, codeHashes []string, at time.Time) (bool, error)
	// DisableTOTP removes the authenticator, backup codes and remembered devices.
	DisableTOTP(ctx context.Context, userID string) error
	// UseTOTPStep records a step as used and reports false when it (or a later one) was used already.
	UseTOTPStep(ctx context.Context, userID string, step int64) (bool, error)

	ReplaceBackupCodes(ctx context.Context, userID string, codeHashes []string) error
	BackupCodesRemaining(ctx context.Context, userID string) (int, error)
	// ConsumeBackupCode marks an unused code used and reports whether this call did it.
	ConsumeBackupCode(ctx context.Context, userID, codeHash string) (bool, error)

	CreateChallenge(ctx context.Context, userID, tokenHash string, expires time.Time) error
	// ChallengeByHash returns a live (unused, unexpired) challenge. ErrChallengeExpired otherwise.
	ChallengeByHash(ctx context.Context, tokenHash string, now time.Time) (Challenge, error)
	// AddChallengeAttempt increments the wrong-code count and returns the new value.
	AddChallengeAttempt(ctx context.Context, tokenHash string) (int, error)
	// ConsumeChallenge marks the challenge used and reports whether this call did it.
	ConsumeChallenge(ctx context.Context, tokenHash string, now time.Time) (bool, error)

	CreateTrustedDevice(ctx context.Context, userID, tokenHash string, expires time.Time) error
	IsTrustedDevice(ctx context.Context, userID, tokenHash string, now time.Time) (bool, error)
	// PurgeTwoFactor deletes expired challenges and remembered devices.
	PurgeTwoFactor(ctx context.Context, now time.Time) (int, error)
}
