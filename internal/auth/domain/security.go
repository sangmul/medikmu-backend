package domain

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Signing PIN rules: 5 wrong PINs within 15 minutes lock signing for 15 minutes.
const (
	PinMaxFailures     = 5
	PinFailureWindow   = 15 * time.Minute
	PinLockDuration    = 15 * time.Minute
	SigningTokenTTL    = 2 * time.Minute
	AuthEventRetention = 365 * 24 * time.Hour
)

// Errors of the security features.
var (
	ErrSessionNotFound  = errors.New("session not found")
	ErrInvalidPin       = errors.New("invalid signing pin")
	ErrSigningPinNotSet = errors.New("signing pin is not set")
	// ErrSigningRoleRequired: the session acts as a role that cannot hold a signing PIN (for example a solo owner acting as admin). It still matches ErrForbidden.
	ErrSigningRoleRequired = fmt.Errorf("the signing pin needs a clinical role: %w", ErrForbidden)
	ErrPhoneNotVerified    = errors.New("phone is not verified")
)

// SigningLockedError means signing is locked after too many wrong PINs.
type SigningLockedError struct{ RetryAfter time.Duration }

func (e *SigningLockedError) Error() string { return "signing is locked" }

// Session is one signed-in device: a refresh-token family.
type Session struct {
	ID           string // the family id
	UserID       string
	DeviceName   string
	Platform     string // web | android | ios | unknown
	IP           string
	UserAgent    string
	FacilityID   string // the facility the session is currently in; empty in the personal context
	CreatedAt    time.Time
	LastActiveAt time.Time
}

// SecurityPrefs are the editable security settings.
type SecurityPrefs struct {
	AutoLockMinutes   int // 0 = never
	PinOnLabReview    bool
	FailedSigninAlert bool
	SMSBackup         bool
}

// DefaultSecurityPrefs apply until the user saves.
func DefaultSecurityPrefs() SecurityPrefs {
	return SecurityPrefs{AutoLockMinutes: 15, PinOnLabReview: true, FailedSigninAlert: true}
}

// SecurityState is the prefs plus the read-only facts.
type SecurityState struct {
	SecurityPrefs
	SigningPinSet     bool
	PasswordChangedAt *time.Time
	TwoStepEnabled    bool
}

// PinState is what the PIN check needs.
type PinState struct {
	Hash        string // empty when no PIN is set
	LockedUntil time.Time
}

// ActivityEvent is one entry of the caller's sign-in and credential activity.
type ActivityEvent struct {
	ID        string
	Kind      string
	UserAgent string
	At        time.Time
}

// EventCursor is the keyset position: older than (At, ID) comes next.
type EventCursor struct {
	At time.Time
	ID string
}

// SecurityStore is the persistence port for sessions, activity, security settings and the signing PIN. The Postgres
// store implements it next to Store.
type SecurityStore interface {
	CreateSession(ctx context.Context, s Session) error
	// TouchSession records activity, at most once a minute per session.
	TouchSession(ctx context.Context, id string, at time.Time) error
	// ActiveSessions lists the user's sessions that can still refresh, most recently active first.
	ActiveSessions(ctx context.Context, userID string, now time.Time) ([]Session, error)
	// RevokeSession revokes one of the user's active sessions. false when it is not the user's or not active.
	RevokeSession(ctx context.Context, userID, id string, at time.Time) (bool, error)
	// RevokeOtherSessions revokes every active session except keep and returns how many.
	RevokeOtherSessions(ctx context.Context, userID, keep string, at time.Time) (int, error)

	AuthEvents(ctx context.Context, userID string, kinds []string, after *EventCursor, limit int) ([]ActivityEvent, error)
	LatestFailedSignIn(ctx context.Context, userID string, since time.Time) (*ActivityEvent, error)
	// PurgeSecurity deletes auth events and idle sessions older than the cutoff, and expired signing tokens.
	PurgeSecurity(ctx context.Context, before, now time.Time) (int, error)

	Security(ctx context.Context, userID string) (SecurityState, error)
	SaveSecurityPrefs(ctx context.Context, userID string, p SecurityPrefs) error

	PinState(ctx context.Context, userID string) (PinState, error)
	// SetSigningPin stores the hash, clears failures and invalidates the user's signing tokens.
	SetSigningPin(ctx context.Context, userID, hash string, at time.Time) error
	// BeginPinAttempt reserves one PIN attempt before the PIN is checked, so concurrent guesses cannot exceed the limit.
	// It returns the lock expiry when signing is locked (the attempt is refused), zero otherwise. The 6th attempt
	// inside the 15-minute window finds signing locked for 15 minutes.
	BeginPinAttempt(ctx context.Context, userID string, now time.Time) (time.Time, error)
	// ResetPinFailures clears the attempt count after a correct PIN.
	ResetPinFailures(ctx context.Context, userID string) error

	CreateSigningToken(ctx context.Context, userID, tokenHash string, expires time.Time) error
	// ConsumeSigningToken marks the user's token used if it is unused and not expired; true when this call did it.
	ConsumeSigningToken(ctx context.Context, userID, tokenHash string, now time.Time) (bool, error)
}
