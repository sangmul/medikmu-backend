// Package service implements the auth use cases: register, login, refresh, logout, switch facility.
package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/mail"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/auth/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/mailer"
	"github.com/sangmul/medikmu-backend/internal/platform/sms"
)

// Config configures token issuing. JWTSecret must be at least 32 bytes.
type Config struct {
	JWTSecret  []byte
	Issuer     string
	AccessTTL  time.Duration
	RefreshTTL time.Duration

	// Mailer delivers OTP codes and notices. Defaults to a log-only mailer that never prints bodies.
	Mailer mailer.Mailer
	// MailSync delivers e-mail inside the request instead of in the background. Tests set it.
	MailSync bool
	// Now overrides the clock (tests). Defaults to time.Now.
	Now func() time.Time
	// Audit records session revocations and signing PIN changes. Nil: not recorded.
	Audit audit.Recorder
	// TOTPKey is the 32-byte AES-256 key that encrypts authenticator secrets. Empty: derived from JWTSecret (development
	// and tests only; production passes TOTP_ENC_KEY).
	TOTPKey []byte
	// Notifier sends a security notification when two-step verification changes. Nil: none.
	Notifier Notifier
	// SMS delivers phone codes. Nil: phone OTP answers sms_unavailable (production has no provider yet).
	SMS sms.Sender
	// Avatars links and serves profile pictures. Nil: avatars are refused.
	Avatars domain.AvatarFiles
}

// Service holds the auth use cases.
type Service struct {
	store domain.Store
	sec   domain.SecurityStore  // sessions, activity, settings, signing PIN; nil when the store has none
	tf    domain.TwoFactorStore // two-step verification; nil when the store has none
	ph    domain.PhoneStore     // phone sign-in and verification; nil when the store has none
	cfg   Config
	now   func() time.Time
	// dummyHash is verified against when the user does not exist, so login timing
	// does not reveal whether an email is registered.
	dummyHash string
	otpKey    []byte // HMAC key for OTP hashes, derived from the JWT secret
	totpKey   []byte // AES-256 key for authenticator secrets
}

// New builds a Service. It returns an error for an unusable configuration.
func New(store domain.Store, cfg Config) (*Service, error) {
	if len(cfg.JWTSecret) < 32 {
		return nil, errors.New("auth: JWT secret must be at least 32 bytes")
	}
	if cfg.AccessTTL <= 0 || cfg.RefreshTTL <= 0 {
		return nil, errors.New("auth: token TTLs must be positive")
	}
	if cfg.Issuer == "" {
		cfg.Issuer = "medikmu"
	}
	dummy, err := hashPassword(rand.Text())
	if err != nil {
		return nil, err
	}
	if cfg.Mailer == nil {
		cfg.Mailer = mailer.Log{}
	}
	key := sha256.Sum256(append([]byte("medikmu/otp/v1:"), cfg.JWTSecret...))
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	totpKey := cfg.TOTPKey
	if len(totpKey) == 0 {
		k := sha256.Sum256(append([]byte("medikmu/totp/v1:"), cfg.JWTSecret...))
		totpKey = k[:]
	}
	if len(totpKey) != 32 {
		return nil, errors.New("auth: TOTP key must be 32 bytes")
	}
	sec, _ := store.(domain.SecurityStore)
	tf, _ := store.(domain.TwoFactorStore)
	ph, _ := store.(domain.PhoneStore)
	return &Service{store: store, sec: sec, tf: tf, ph: ph, cfg: cfg, now: now, dummyHash: dummy, otpKey: key[:], totpKey: totpKey}, nil
}

// RegisterInput is the data needed to create an account.
type RegisterInput struct {
	Email    string
	Phone    string // optional
	Password string
	FullName string
}

// Register creates a patient account and signs the user in.
func (s *Service) Register(ctx context.Context, in RegisterInput) (domain.TokenPair, error) {
	email := normalizeEmail(in.Email)
	fields := map[string]string{}
	if _, err := mail.ParseAddress(email); err != nil || strings.ContainsAny(email, " <>") {
		fields["email"] = "format email tidak valid"
	}
	if n := utf8.RuneCountInString(in.Password); n < 12 || n > 128 {
		fields["password"] = "kata sandi harus 12-128 karakter"
	}
	name := strings.TrimSpace(in.FullName)
	if name == "" || utf8.RuneCountInString(name) > 120 {
		fields["full_name"] = "nama wajib diisi (maksimal 120 karakter)"
	}
	phone, msg := normalizePhone(in.Phone)
	if msg != "" {
		fields["phone"] = msg
	}
	if len(fields) > 0 {
		return domain.TokenPair{}, &domain.ValidationError{Fields: fields}
	}

	hash, err := hashPassword(in.Password)
	if err != nil {
		return domain.TokenPair{}, err
	}
	user, err := s.store.CreateUser(ctx, domain.User{
		Email:        email,
		Phone:        phone,
		PasswordHash: hash,
		FullName:     name,
	})
	if err != nil {
		return domain.TokenPair{}, err
	}
	return s.startSession(ctx, user.ID, "", "")
}

// Login verifies credentials and starts a session. If the user belongs to exactly one
// facility it becomes the active facility; otherwise use SwitchFacility.
//
// After domain.LockoutAfter consecutive failures for an e-mail the account is throttled with exponential
// backoff (*domain.RateLimitError, code too_many_attempts). The counter is keyed by the e-mail hash, so unknown
// e-mails are throttled identically.
func (s *Service) Login(ctx context.Context, email, password string) (domain.TokenPair, error) {
	res, err := s.SignIn(ctx, LoginInput{Email: email, Password: password})
	if err != nil {
		return domain.TokenPair{}, err
	}
	if res.Pair == nil {
		return domain.TokenPair{}, domain.ErrTwoFactorRequired
	}
	return *res.Pair, nil
}

// SignIn checks the credentials. An account with two-step verification gets a Challenge instead of tokens unless the
// request carries a remembered device token; the failure counter then stays until the second step succeeds.
func (s *Service) SignIn(ctx context.Context, in LoginInput) (SignInResult, error) {
	email := normalizeEmail(in.Email)
	password := in.Password
	key := emailHash(email)
	now := s.now()
	if until, err := s.store.Throttle(ctx, key); err != nil {
		return SignInResult{}, err
	} else if until.After(now) {
		return SignInResult{}, &domain.RateLimitError{Code: "too_many_attempts", RetryAfter: until.Sub(now)}
	}

	user, err := s.store.UserByEmail(ctx, email)
	known := err == nil
	if errors.Is(err, domain.ErrNotFound) {
		_, _ = verifyPassword(password, s.dummyHash) // equalize timing
	} else if err != nil {
		return SignInResult{}, err
	}
	ok := false
	if known {
		var verr error
		ok, verr = verifyPassword(password, user.PasswordHash)
		ok = ok && verr == nil
	}
	if !ok {
		if _, err := s.store.RecordLoginFailure(ctx, key, now); err != nil {
			return SignInResult{}, err
		}
		s.event(ctx, user.ID, key, domain.EventSignInFailed)
		return SignInResult{}, domain.ErrInvalidCredentials
	}

	if need, err := s.needsSecondStep(ctx, user.ID, in.DeviceToken); err != nil {
		return SignInResult{}, err
	} else if need {
		ch, err := s.newChallenge(ctx, user.ID)
		if err != nil {
			return SignInResult{}, err
		}
		return SignInResult{Challenge: ch}, nil
	}
	pair, err := s.completeSignIn(ctx, user, key)
	if err != nil {
		return SignInResult{}, err
	}
	return SignInResult{Pair: &pair}, nil
}

// completeSignIn starts the session once every factor passed.
func (s *Service) completeSignIn(ctx context.Context, user domain.User, key string) (domain.TokenPair, error) {
	memberships, err := s.store.Memberships(ctx, user.ID)
	if err != nil {
		return domain.TokenPair{}, err
	}
	// A user who belongs to exactly one facility starts in it (two roles there, as a solo owner, still count as one).
	facilityID := ""
	for i, m := range memberships {
		if i == 0 {
			facilityID = m.FacilityID
		} else if m.FacilityID != facilityID {
			facilityID = ""
			break
		}
	}
	pair, err := s.startSession(ctx, user.ID, facilityID, "")
	if err != nil {
		return domain.TokenPair{}, err
	}
	if err := s.store.ResetThrottle(ctx, key); err != nil {
		return domain.TokenPair{}, err
	}
	s.event(ctx, user.ID, key, domain.EventSignIn)
	return pair, nil
}

// Refresh rotates a refresh token. Presenting an already-used token is treated as theft:
// the whole session family is revoked.
func (s *Service) Refresh(ctx context.Context, refreshToken string) (domain.TokenPair, error) {
	now := s.now()
	old, err := s.consume(ctx, refreshToken, now)
	if err != nil {
		return domain.TokenPair{}, err
	}
	// The role the session chose is kept; if it is no longer held, the facility's default applies.
	pair, err := s.issue(ctx, old.UserID, old.FamilyID, old.FacilityID, old.Role, false, now)
	if err != nil {
		return domain.TokenPair{}, err
	}
	s.touchSession(ctx, old.FamilyID, now)
	return pair, nil
}

// Logout revokes the session the refresh token belongs to. Unknown tokens are ignored.
func (s *Service) Logout(ctx context.Context, refreshToken string) error {
	t, err := s.store.RefreshTokenByHash(ctx, hashToken(refreshToken))
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.store.RevokeFamily(ctx, t.FamilyID, s.now())
}

// SwitchFacility is SwitchFacilityAs with the facility's default role.
func (s *Service) SwitchFacility(ctx context.Context, userID, refreshToken, facilityID string) (domain.TokenPair, error) {
	return s.SwitchFacilityAs(ctx, userID, refreshToken, facilityID, "")
}

// SwitchFacilityAs moves the session to another facility the user belongs to and returns new tokens.
// An empty facilityID switches to the personal (patient) context. role picks which of the user's roles in the facility the
// session acts as; only the owner of a solo practice holds two (ADR 0010). Empty means the facility's default (admin when held).
// A role the user does not hold is ErrForbidden; a role without a facility is a validation error.
func (s *Service) SwitchFacilityAs(ctx context.Context, userID, refreshToken, facilityID, role string) (domain.TokenPair, error) {
	if facilityID == "" && role != "" {
		return domain.TokenPair{}, &domain.ValidationError{Fields: map[string]string{"role": "peran hanya berlaku bersama facility_id"}}
	}
	// Check membership before consuming the refresh token, so a rejected switch
	// does not burn the caller's session.
	if facilityID != "" {
		if _, ok, err := s.resolveRole(ctx, userID, facilityID, role, true); err != nil {
			return domain.TokenPair{}, err
		} else if !ok {
			return domain.TokenPair{}, domain.ErrForbidden
		}
	}
	now := s.now()
	old, err := s.consume(ctx, refreshToken, now)
	if err != nil {
		return domain.TokenPair{}, err
	}
	if old.UserID != userID {
		_ = s.store.RevokeFamily(ctx, old.FamilyID, now)
		return domain.TokenPair{}, domain.ErrInvalidToken
	}
	return s.issue(ctx, userID, old.FamilyID, facilityID, role, true, now)
}

// Me returns the current user and memberships.
func (s *Service) Me(ctx context.Context, userID string) (domain.Me, error) {
	user, err := s.store.UserByID(ctx, userID)
	if err != nil {
		return domain.Me{}, err
	}
	memberships, err := s.store.Memberships(ctx, userID)
	if err != nil {
		return domain.Me{}, err
	}
	me := domain.Me{User: user, Memberships: memberships}
	if p, ok := authctx.From(ctx); ok && p.UserID == userID {
		me.ActiveFacilityID, me.ActiveRole = p.FacilityID, p.Role
	}
	if user.AvatarFileID != "" && s.cfg.Avatars != nil {
		if url, err := s.cfg.Avatars.URL(ctx, userID, user.AvatarFileID); err == nil {
			me.AvatarURL = url
		} else {
			slog.Warn("avatar url failed", "user_id", userID, "error", err)
		}
	}
	return me, nil
}

// UpdateProfile changes the caller's display name and phone. An empty phone clears it; changing the phone
// resets its verification.
func (s *Service) UpdateProfile(ctx context.Context, userID, fullName, phone string) (domain.User, error) {
	fields := map[string]string{}
	name := strings.TrimSpace(fullName)
	if name == "" || utf8.RuneCountInString(name) > 120 {
		fields["full_name"] = "nama wajib diisi (maksimal 120 karakter)"
	}
	phone, msg := normalizePhone(phone)
	if msg != "" {
		fields["phone"] = msg
	}
	if len(fields) > 0 {
		return domain.User{}, &domain.ValidationError{Fields: fields}
	}
	return s.store.UpdateProfile(ctx, userID, name, phone)
}

// consume validates a refresh token and marks it used. On reuse it revokes the family.
func (s *Service) consume(ctx context.Context, token string, now time.Time) (domain.RefreshToken, error) {
	if token == "" {
		return domain.RefreshToken{}, domain.ErrInvalidToken
	}
	t, err := s.store.RefreshTokenByHash(ctx, hashToken(token))
	if errors.Is(err, domain.ErrNotFound) {
		return domain.RefreshToken{}, domain.ErrInvalidToken
	}
	if err != nil {
		return domain.RefreshToken{}, err
	}
	if t.RevokedAt != nil || !now.Before(t.ExpiresAt) {
		return domain.RefreshToken{}, domain.ErrInvalidToken
	}
	won, err := s.store.MarkRefreshTokenUsed(ctx, t.ID, now)
	if err != nil {
		return domain.RefreshToken{}, err
	}
	if !won || t.UsedAt != nil {
		if err := s.store.RevokeFamily(ctx, t.FamilyID, now); err != nil {
			return domain.RefreshToken{}, err
		}
		return domain.RefreshToken{}, domain.ErrInvalidToken
	}
	return t, nil
}

func (s *Service) startSession(ctx context.Context, userID, facilityID, role string) (domain.TokenPair, error) {
	familyID, now := newID(), s.now()
	pair, err := s.issue(ctx, userID, familyID, facilityID, role, true, now)
	if err != nil {
		return domain.TokenPair{}, err
	}
	if err := s.startedSession(ctx, userID, familyID, now); err != nil {
		return domain.TokenPair{}, err
	}
	return pair, nil
}

// issue creates an access token and a new refresh token in the given family. want is the role the session asks to act as
// ("" = the facility's default); with strict a role the user does not hold is ErrForbidden, otherwise it falls back to the default.
func (s *Service) issue(ctx context.Context, userID, familyID, facilityID, want string, strict bool, now time.Time) (domain.TokenPair, error) {
	role, remember := "", ""
	if facilityID != "" {
		r, ok, err := s.resolveRole(ctx, userID, facilityID, want, strict)
		if err != nil {
			return domain.TokenPair{}, err
		}
		if !ok {
			return domain.TokenPair{}, domain.ErrForbidden
		}
		role = r.role
		if r.several {
			remember = role // only a real choice is stored; a single role is re-read at every refresh
		}
	}

	access, err := s.signAccess(userID, facilityID, role, familyID, now)
	if err != nil {
		return domain.TokenPair{}, fmt.Errorf("sign access token: %w", err)
	}
	refresh, hash, err := newRefreshToken()
	if err != nil {
		return domain.TokenPair{}, err
	}
	if err := s.store.InsertRefreshToken(ctx, domain.RefreshToken{
		UserID:     userID,
		FamilyID:   familyID,
		TokenHash:  hash,
		FacilityID: facilityID,
		Role:       remember,
		ExpiresAt:  now.Add(s.cfg.RefreshTTL),
	}); err != nil {
		return domain.TokenPair{}, err
	}
	return domain.TokenPair{
		AccessToken:  access,
		RefreshToken: refresh,
		ExpiresIn:    int(s.cfg.AccessTTL.Seconds()),
	}, nil
}

// resolved is the role a session acts as in a facility.
type resolved struct {
	role    string
	several bool // the user holds more than one role there
}

// resolveRole picks the role a session acts as in a facility. A user holds one role per facility, except the owner of a solo
// practice (admin and doctor). want "" gives the default: admin when held, otherwise the first role. A want the user does not
// hold is not found when strict, and the default otherwise. ok is false when the user is not a member at all.
func (s *Service) resolveRole(ctx context.Context, userID, facilityID, want string, strict bool) (resolved, bool, error) {
	memberships, err := s.store.Memberships(ctx, userID)
	if err != nil {
		return resolved{}, false, err
	}
	var roles []string
	for _, m := range memberships {
		if m.FacilityID == facilityID {
			roles = append(roles, m.Role)
		}
	}
	if len(roles) == 0 {
		return resolved{}, false, nil
	}
	r := resolved{role: roles[0], several: len(roles) > 1}
	for _, x := range roles {
		if x == domain.RoleAdmin {
			r.role = x
		}
	}
	if want != "" {
		held := false
		for _, x := range roles {
			if x == want {
				held = true
			}
		}
		switch {
		case held:
			r.role = want
		case strict:
			return resolved{}, false, nil
		}
	}
	return r, true, nil
}

// accountKey keys login throttling and auth events: the e-mail hash, or an ID-based hash for an account with no e-mail.
func accountKey(u domain.User) string {
	if u.Email != "" {
		return emailHash(u.Email)
	}
	sum := sha256.Sum256([]byte("uid:" + u.ID))
	return hex.EncodeToString(sum[:])
}

func normalizeEmail(e string) string { return strings.ToLower(strings.TrimSpace(e)) }

// normalizePhone keeps digits (and a leading +) so "0812-3456-7890" and "081234567890" are the same number.
// An empty phone is valid (it is optional). The message is non-empty when the number is unusable.
func normalizePhone(phone string) (normalized, msg string) {
	phone = strings.TrimSpace(phone)
	if phone == "" {
		return "", ""
	}
	digits := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, phone)
	if len(digits) < 9 || len(digits) > 15 {
		return "", "nomor telepon harus 9-15 digit"
	}
	if strings.HasPrefix(phone, "+") {
		return "+" + digits, ""
	}
	return digits, ""
}
