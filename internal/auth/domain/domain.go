// Package domain holds the auth module's types, errors and the storage interface.
// It has no HTTP or SQL dependencies.
package domain

import (
	"context"
	"errors"
	"time"
)

// Roles a user can hold inside a facility.
const (
	RoleAdmin      = "admin"
	RoleDoctor     = "doctor"
	RoleNurse      = "nurse"
	RolePharmacist = "pharmacist"
	RoleFinance    = "finance"
	RoleStaff      = "staff"
)

// User is an account. A user is a patient by default and may also be staff of facilities.
type User struct {
	ID    string
	Email string
	Phone string // optional
	// PhoneVerified is true once the phone was confirmed by OTP.
	PhoneVerified bool
	// EmailVerified is true once the e-mail was confirmed by OTP. It does not block sign-in.
	EmailVerified bool
	PasswordHash  string // empty for a phone-only account that has not set a password
	FullName      string
	AvatarFileID  string // empty when none
	Locale        string // "id" or "en"
	CreatedAt     time.Time
}

// Membership links a user to a facility with a role.
type Membership struct {
	FacilityID         string
	Role               string
	FacilityName       string
	FacilityKind       string
	ClinicClass        string // clinics only
	VerificationStatus string
	JoinedAt           time.Time
}

// RefreshToken is the stored (hashed) form of a refresh token.
type RefreshToken struct {
	ID         string
	UserID     string
	FamilyID   string
	TokenHash  string
	FacilityID string // empty when no facility is active
	Role       string // role the session acts as in FacilityID; empty = the default for the facility (see ADR 0010)
	ExpiresAt  time.Time
	UsedAt     *time.Time
	RevokedAt  *time.Time
}

// TokenPair is what clients receive after authenticating.
type TokenPair struct {
	AccessToken  string
	RefreshToken string
	ExpiresIn    int // access token lifetime in seconds
}

// Me is the current user with their memberships.
type Me struct {
	User        User
	Memberships []Membership
	// ActiveFacilityID and ActiveRole are the facility and role of the calling token; empty in the personal context.
	ActiveFacilityID string
	ActiveRole       string
	AvatarURL        string // short-lived download URL; empty when there is no avatar
}

// Sentinel errors. Handlers map these to HTTP statuses; messages never reveal which check failed.
var (
	ErrNotFound           = errors.New("not found")
	ErrEmailTaken         = errors.New("email already registered")
	ErrPhoneTaken         = errors.New("phone already registered")
	ErrInvalidCredentials = errors.New("invalid credentials")
	ErrInvalidToken       = errors.New("invalid token")
	ErrForbidden          = errors.New("forbidden")

	ErrWrongPassword        = errors.New("current password is wrong") // authenticated re-check failed (403)
	ErrPasswordInvalid      = errors.New("password invalid")          // POST /auth/verify-password: the password does not match (403)
	ErrOTPInvalid           = errors.New("otp invalid")
	ErrOTPExpired           = errors.New("otp expired")
	ErrOTPAttemptsExceeded  = errors.New("otp attempts exceeded")
	ErrResetTokenInvalid    = errors.New("reset token invalid")
	ErrEmailAlreadyVerified = errors.New("email already verified")

	ErrRegistrationTokenInvalid = errors.New("registration token invalid")
	ErrPhoneMissing             = errors.New("account has no phone")
	ErrPhoneAlreadyVerified     = errors.New("phone already verified")
	ErrSMSUnavailable           = errors.New("sms unavailable")
	ErrFileNotFound             = errors.New("file not found")
)

// RateLimitError means the caller must wait. Code is the stable API error code
// (too_many_requests or too_many_attempts).
type RateLimitError struct {
	Code       string
	RetryAfter time.Duration
}

func (e *RateLimitError) Error() string { return "rate limited: " + e.Code }

// OTP purposes.
const (
	PurposePasswordReset     = "password_reset"
	PurposeEmailVerification = "email_verification"
	PurposeEmailChange       = "email_change"
	PurposeResetToken        = "reset_token" // single-use token issued after a password_reset OTP

	PurposePhoneSignIn       = "phone_sign_in"
	PurposePhoneReset        = "phone_reset"
	PurposePhoneVerification = "phone_verification"
	PurposeRegistrationToken = "registration_token" // single-use token that lets a verified new phone create an account
)

// OTP is a stored one-time code (or reset token). Only keyed hashes are persisted.
type OTP struct {
	ID         string
	UserID     string
	Purpose    string
	Target     string
	CodeHash   string
	Attempts   int
	ExpiresAt  time.Time
	ConsumedAt *time.Time
	CreatedAt  time.Time
	IP         string // requester address, for the per-IP hourly limit
}

// Auth event kinds.
const (
	EventSignIn         = "sign_in"
	EventSignInFailed   = "sign_in_failed"
	EventPasswordChange = "password_changed"
	EventPasswordReset  = "password_reset"
	EventEmailChanged   = "email_changed"

	EventSigningPinChanged = "signing_pin_changed"
	EventTwoFactorEnabled  = "two_factor_enabled"
	EventTwoFactorDisabled = "two_factor_disabled"
)

// AuthEvent is a sign-in or credential event. EmailHash is the sha256 of the lowercased e-mail.
type AuthEvent struct {
	UserID    string
	EmailHash string
	Kind      string
	IP        string
	UserAgent string
	At        time.Time
}

// ClientInfo describes the caller's network context, for auth events and sessions.
type ClientInfo struct {
	IP         string
	UserAgent  string
	DeviceName string // from X-Device-Name; empty when the client did not send one
	Platform   string // from X-Platform (web, android, ios); empty when not sent
}

type clientKey struct{}

// WithClient stores the caller's network info in ctx.
func WithClient(ctx context.Context, c ClientInfo) context.Context {
	return context.WithValue(ctx, clientKey{}, c)
}

// ClientFrom returns the caller's network info, or zero if none was set.
func ClientFrom(ctx context.Context) ClientInfo {
	c, _ := ctx.Value(clientKey{}).(ClientInfo)
	return c
}

// ValidationError lists invalid fields (field name -> reason). Code overrides the API error code
// (default validation_failed), e.g. weak_password.
type ValidationError struct {
	Fields map[string]string
	Code   string
}

func (e *ValidationError) Error() string { return "validation failed" }

// Store is the persistence port implemented by internal/auth/store.
type Store interface {
	CreateUser(ctx context.Context, u User) (User, error) // ErrEmailTaken, ErrPhoneTaken
	UserByEmail(ctx context.Context, email string) (User, error)
	UserByID(ctx context.Context, id string) (User, error)
	Memberships(ctx context.Context, userID string) ([]Membership, error)
	// UpdateProfile sets name and phone ("" clears it). Changing the phone resets PhoneVerified.
	// ErrPhoneTaken, ErrNotFound.
	UpdateProfile(ctx context.Context, userID, fullName, phone string) (User, error)

	InsertRefreshToken(ctx context.Context, t RefreshToken) error
	RefreshTokenByHash(ctx context.Context, hash string) (RefreshToken, error)
	// MarkRefreshTokenUsed atomically sets used_at if it was unset and reports whether it did.
	MarkRefreshTokenUsed(ctx context.Context, id string, at time.Time) (bool, error)
	RevokeFamily(ctx context.Context, familyID string, at time.Time) error
	// RevokeUserSessions revokes every refresh-token family of the user except exceptFamily ("" = none).
	RevokeUserSessions(ctx context.Context, userID, exceptFamily string, at time.Time) error

	// SetPassword replaces the password hash.
	SetPassword(ctx context.Context, userID, hash string) error
	MarkEmailVerified(ctx context.Context, userID string, at time.Time) error
	// ChangeEmail sets a new (already normalized) e-mail and marks it verified. ErrEmailTaken.
	ChangeEmail(ctx context.Context, userID, email string, at time.Time) error

	// CreateOTP invalidates any active code for the same (purpose, target) -- and, for user-bound purposes,
	// the same user and purpose -- then stores o.
	CreateOTP(ctx context.Context, o OTP, at time.Time) (OTP, error)
	// ActiveOTPByTarget returns the unconsumed code for (purpose, target). ErrNotFound if none.
	ActiveOTPByTarget(ctx context.Context, purpose, target string) (OTP, error)
	// ActiveOTPByUser returns the unconsumed code for (user, purpose). ErrNotFound if none.
	ActiveOTPByUser(ctx context.Context, userID, purpose string) (OTP, error)
	// AddOTPAttempt atomically increments attempts and returns the new count.
	AddOTPAttempt(ctx context.Context, id string) (int, error)
	// ConsumeOTP atomically marks the code consumed and reports whether this call did it.
	ConsumeOTP(ctx context.Context, id string, at time.Time) (bool, error)
	// CountOTPsSince counts codes created for (purpose, target) since t, consumed or not.
	CountOTPsSince(ctx context.Context, purpose, target string, since time.Time) (int, error)
	// LastOTPAt returns when the latest code for (purpose, target) was created (zero if none).
	LastOTPAt(ctx context.Context, purpose, target string) (time.Time, error)

	// Throttle returns the lock expiry for keyHash (zero if not locked).
	Throttle(ctx context.Context, keyHash string) (lockedUntil time.Time, err error)
	// RecordLoginFailure increments the failure count and, from the 5th consecutive failure, locks the key
	// with exponential backoff. It returns the lock expiry (zero if not locked).
	RecordLoginFailure(ctx context.Context, keyHash string, now time.Time) (time.Time, error)
	ResetThrottle(ctx context.Context, keyHash string) error

	InsertAuthEvent(ctx context.Context, e AuthEvent) error
}

// Login throttling: from LockoutAfter consecutive failures the account is locked with exponential backoff.
const LockoutAfter = 5

// LockDuration is the lock for the given consecutive failure count: 1 minute at the 5th failure,
// doubling each time, capped at 15 minutes. Zero below LockoutAfter.
func LockDuration(failures int) time.Duration {
	if failures < LockoutAfter {
		return 0
	}
	exp := min(failures-LockoutAfter, 10)
	return min(time.Minute<<exp, 15*time.Minute)
}

// PhoneStore is the optional port for phone sign-in, registration and verification. The Postgres store and
// authtest.MemStore implement it; the service refuses the phone features when the store does not.
type PhoneStore interface {
	// UserByPhone finds the account holding any of the candidate spellings of one number. ErrNotFound.
	UserByPhone(ctx context.Context, candidates []string) (User, error)
	// CreatePhoneUser creates an account with no e-mail and no password; the phone is stored verified.
	// ErrPhoneTaken.
	CreatePhoneUser(ctx context.Context, u User, at time.Time) (User, error)
	// ReleasePhone clears the phone of an account that holds it unverified. It reports whether one was released.
	ReleasePhone(ctx context.Context, candidates []string) (bool, error)
	// MarkPhoneVerified sets phone_verified_at. ErrNotFound.
	MarkPhoneVerified(ctx context.Context, userID string, at time.Time) error
	// OTPByID returns an unconsumed code by ID. ErrNotFound.
	OTPByID(ctx context.Context, id string) (OTP, error)
	// CountOTPsByIPSince counts codes of the given purposes requested from ip since t.
	CountOTPsByIPSince(ctx context.Context, purposes []string, ip string, since time.Time) (int, error)
	// SetAvatar sets (fileID) or clears ("") the avatar.
	SetAvatar(ctx context.Context, userID, fileID string) error
	// SetLocale sets "id" or "en".
	SetLocale(ctx context.Context, userID, locale string) error
}

// AvatarFiles checks and links an uploaded file as the avatar, and builds download URLs.
type AvatarFiles interface {
	// Attach links the file to the user as their avatar. ErrFileNotFound when the caller does not own it.
	Attach(ctx context.Context, userID, fileID string) error
	// URL returns a download URL for the avatar file.
	URL(ctx context.Context, userID, fileID string) (string, error)
}
