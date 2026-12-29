package service

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"regexp"
	"time"

	"github.com/sangmul/medikmu-backend/internal/auth/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

var errNoSecurityStore = errors.New("auth: the store does not implement domain.SecurityStore")

// Roles that sign prescriptions, notes and documents, and so may have a signing PIN.
var signerRoles = map[string]bool{"doctor": true, "nurse": true, "pharmacist": true}

func isStaff(who authctx.Principal) bool {
	return who.UserID != "" && who.HasFacility() && who.Role != ""
}
func isSigner(who authctx.Principal) bool {
	return who.UserID != "" && who.HasFacility() && signerRoles[who.Role]
}

// record writes an audit entry. Like the other modules it runs after the change and returns its error.
func (s *Service) record(ctx context.Context, who authctx.Principal, action, resource, resourceID string, meta map[string]any) error {
	if s.cfg.Audit == nil {
		return nil
	}
	return s.cfg.Audit.Record(ctx, audit.Entry{FacilityID: who.FacilityID, ActorID: who.UserID, ActorRole: who.Role,
		Action: action, Resource: resource, ResourceID: resourceID, Metadata: meta})
}

// --- sessions ---

// SessionView is a session as listed to its owner.
type SessionView struct {
	domain.Session
	Current bool
}

// startedSession records a new session (refresh-token family) with the device details of the request.
func (s *Service) startedSession(ctx context.Context, userID, familyID string, now time.Time) error {
	if s.sec == nil {
		return nil
	}
	c := domain.ClientFrom(ctx)
	name, platform := describeClient(c)
	return s.sec.CreateSession(ctx, domain.Session{ID: familyID, UserID: userID, DeviceName: name, Platform: platform,
		IP: c.IP, UserAgent: c.UserAgent, CreatedAt: now})
}

// touchSession records activity on a refresh; a failure is logged, never returned.
func (s *Service) touchSession(ctx context.Context, familyID string, now time.Time) {
	if s.sec == nil {
		return
	}
	if err := s.sec.TouchSession(ctx, familyID, now); err != nil {
		slog.Error("touch session failed", "error", err)
	}
}

// Sessions lists the caller's signed-in devices.
func (s *Service) Sessions(ctx context.Context, who authctx.Principal) ([]SessionView, error) {
	if s.sec == nil {
		return nil, errNoSecurityStore
	}
	list, err := s.sec.ActiveSessions(ctx, who.UserID, s.now())
	if err != nil {
		return nil, err
	}
	out := make([]SessionView, 0, len(list))
	for _, x := range list {
		out = append(out, SessionView{Session: x, Current: who.SessionID != "" && x.ID == who.SessionID})
	}
	return out, nil
}

// RevokeSession signs one of the caller's devices out. Another user's session is indistinguishable from a missing one.
func (s *Service) RevokeSession(ctx context.Context, who authctx.Principal, id string) error {
	if s.sec == nil {
		return errNoSecurityStore
	}
	if !uuidRe.MatchString(id) {
		return domain.ErrSessionNotFound
	}
	ok, err := s.sec.RevokeSession(ctx, who.UserID, id, s.now())
	if err != nil {
		return err
	}
	if !ok {
		return domain.ErrSessionNotFound
	}
	return s.record(ctx, who, "session.revoke", "session", id, nil)
}

// RevokeOtherSessions signs out every device except the caller's current one and returns how many.
func (s *Service) RevokeOtherSessions(ctx context.Context, who authctx.Principal) (int, error) {
	if s.sec == nil {
		return 0, errNoSecurityStore
	}
	if who.SessionID == "" {
		return 0, domain.ErrInvalidToken // an old token does not say which session is current
	}
	n, err := s.sec.RevokeOtherSessions(ctx, who.UserID, who.SessionID, s.now())
	if err != nil {
		return 0, err
	}
	if n > 0 {
		if err := s.record(ctx, who, "session.revoke_others", "session", who.SessionID, map[string]any{"count": n}); err != nil {
			return n, err
		}
	}
	return n, nil
}

// --- activity ---

// ActivityItem is one entry of the caller's security activity.
type ActivityItem struct {
	ID, Kind, DeviceName string
	OK                   bool
	At                   time.Time
}

// Activity is a page of the caller's activity plus the failed-sign-in banner.
type Activity struct {
	Events       []ActivityItem
	Next         *domain.EventCursor
	LatestFailed *ActivityItem
}

var activityKinds = []string{domain.EventSignIn, domain.EventSignInFailed, domain.EventPasswordChange, domain.EventPasswordReset,
	domain.EventTwoFactorEnabled, domain.EventTwoFactorDisabled, domain.EventSigningPinChanged}

const failedAlertWindow = 7 * 24 * time.Hour

// Activity returns the caller's own sign-in and credential events, newest first.
func (s *Service) Activity(ctx context.Context, who authctx.Principal, limit int, after *domain.EventCursor) (Activity, error) {
	if s.sec == nil {
		return Activity{}, errNoSecurityStore
	}
	switch {
	case limit == 0:
		limit = 10
	case limit < 0 || limit > 50:
		return Activity{}, &domain.ValidationError{Fields: map[string]string{"limit": "1-50"}}
	}
	rows, err := s.sec.AuthEvents(ctx, who.UserID, activityKinds, after, limit+1)
	if err != nil {
		return Activity{}, err
	}
	var out Activity
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[limit-1]
		out.Next = &domain.EventCursor{At: last.At, ID: last.ID}
	}
	for _, e := range rows {
		out.Events = append(out.Events, activityItem(e))
	}
	st, err := s.sec.Security(ctx, who.UserID)
	if err != nil {
		return Activity{}, err
	}
	if st.FailedSigninAlert {
		e, err := s.sec.LatestFailedSignIn(ctx, who.UserID, s.now().Add(-failedAlertWindow))
		if err != nil {
			return Activity{}, err
		}
		if e != nil {
			it := activityItem(*e)
			out.LatestFailed = &it
		}
	}
	return out, nil
}

func activityItem(e domain.ActivityEvent) ActivityItem {
	return ActivityItem{ID: e.ID, Kind: e.Kind, DeviceName: deviceNameFromUA(e.UserAgent), OK: e.Kind != domain.EventSignInFailed, At: e.At}
}

// --- security settings ---

// Security returns the caller's security settings and read-only facts. Any staff role.
func (s *Service) Security(ctx context.Context, who authctx.Principal) (domain.SecurityState, error) {
	if s.sec == nil {
		return domain.SecurityState{}, errNoSecurityStore
	}
	if !isStaff(who) {
		return domain.SecurityState{}, domain.ErrForbidden
	}
	return s.sec.Security(ctx, who.UserID)
}

// UpdateSecurity replaces the editable settings. Any staff role.
func (s *Service) UpdateSecurity(ctx context.Context, who authctx.Principal, p domain.SecurityPrefs) (domain.SecurityState, error) {
	if s.sec == nil {
		return domain.SecurityState{}, errNoSecurityStore
	}
	if !isStaff(who) {
		return domain.SecurityState{}, domain.ErrForbidden
	}
	switch p.AutoLockMinutes {
	case 0, 5, 15, 30:
	default:
		return domain.SecurityState{}, &domain.ValidationError{Fields: map[string]string{"auto_lock_minutes": "pilih 0, 5, 15, atau 30"}}
	}
	if p.SMSBackup {
		user, err := s.store.UserByID(ctx, who.UserID)
		if err != nil {
			return domain.SecurityState{}, err
		}
		if !user.PhoneVerified {
			return domain.SecurityState{}, &domain.ValidationError{Code: "phone_not_verified",
				Fields: map[string]string{"sms_backup": "verifikasi nomor telepon dulu"}}
		}
	}
	if err := s.sec.SaveSecurityPrefs(ctx, who.UserID, p); err != nil {
		return domain.SecurityState{}, err
	}
	return s.sec.Security(ctx, who.UserID)
}

// --- signing PIN ---

var pinRe = regexp.MustCompile(`^[0-9]{6}$`)

// checkPinFormat rejects PINs that are easy to guess: all the same digit, runs (123456, 654321) and repeated blocks
// (121212, 123123).
func checkPinFormat(pin string) *domain.ValidationError {
	bad := func(msg string) *domain.ValidationError {
		return &domain.ValidationError{Code: "invalid_pin", Fields: map[string]string{"new_pin": msg}}
	}
	if !pinRe.MatchString(pin) {
		return bad("PIN harus 6 digit angka")
	}
	for period := 1; period <= 3; period++ {
		repeats := true
		for i := period; i < len(pin); i++ {
			if pin[i] != pin[i-period] {
				repeats = false
				break
			}
		}
		if repeats {
			return bad("PIN terlalu mudah ditebak")
		}
	}
	asc, desc := true, true
	for i := 1; i < len(pin); i++ {
		asc = asc && pin[i] == pin[i-1]+1
		desc = desc && pin[i] == pin[i-1]-1
	}
	if asc || desc {
		return bad("PIN terlalu mudah ditebak")
	}
	return nil
}

// SetSigningPin sets or changes the caller's signing PIN. It needs the current password (a wrong one counts toward
// login throttling). Doctor, nurse and pharmacist only.
func (s *Service) SetSigningPin(ctx context.Context, who authctx.Principal, newPin, currentPassword string) error {
	if s.sec == nil {
		return errNoSecurityStore
	}
	if !isSigner(who) {
		return domain.ErrSigningRoleRequired
	}
	if ve := checkPinFormat(newPin); ve != nil {
		return ve
	}
	user, err := s.recheckPassword(ctx, who.UserID, currentPassword)
	if err != nil {
		return err
	}
	hash, err := hashPassword(newPin)
	if err != nil {
		return err
	}
	if err := s.sec.SetSigningPin(ctx, who.UserID, hash, s.now()); err != nil {
		return err
	}
	s.event(ctx, who.UserID, accountKey(user), domain.EventSigningPinChanged)
	return s.record(ctx, who, "signing_pin.change", "user", who.UserID, nil)
}

// VerifySigningPin checks a signing PIN with lockout: 5 wrong PINs in 15 minutes lock signing for 15 minutes. Modules
// that sign (prescriptions, records, documents) call it with the caller's user id. It returns domain.ErrInvalidPin,
// domain.ErrSigningPinNotSet or *domain.SigningLockedError.
func (s *Service) VerifySigningPin(ctx context.Context, userID, pin string) error {
	if s.sec == nil {
		return errNoSecurityStore
	}
	st, err := s.sec.PinState(ctx, userID)
	if err != nil {
		return err
	}
	if st.Hash == "" {
		return domain.ErrSigningPinNotSet
	}
	now := s.now()
	// The attempt is counted before the PIN is checked, so parallel guesses cannot exceed the limit.
	if until, err := s.sec.BeginPinAttempt(ctx, userID, now); err != nil {
		return err
	} else if !until.IsZero() {
		return &domain.SigningLockedError{RetryAfter: until.Sub(now)}
	}
	ok, verr := verifyPassword(pin, st.Hash)
	if verr != nil || !ok {
		return domain.ErrInvalidPin
	}
	return s.sec.ResetPinFailures(ctx, userID)
}

// VerifySigningPinFor checks the PIN of a signer and returns a single-use signing token (120 seconds).
func (s *Service) VerifySigningPinFor(ctx context.Context, who authctx.Principal, pin string) (token string, expiresIn int, err error) {
	if !isSigner(who) {
		return "", 0, domain.ErrSigningRoleRequired
	}
	if err := s.VerifySigningPin(ctx, who.UserID, pin); err != nil {
		return "", 0, err
	}
	token, err = newSigningToken()
	if err != nil {
		return "", 0, err
	}
	if err := s.sec.CreateSigningToken(ctx, who.UserID, hashToken(token), s.now().Add(domain.SigningTokenTTL)); err != nil {
		return "", 0, err
	}
	return token, int(domain.SigningTokenTTL.Seconds()), nil
}

// ConsumeSigningToken accepts a signing token once. A token that is unknown, expired, used or someone else's is
// domain.ErrInvalidPin, so tokens cannot be probed.
func (s *Service) ConsumeSigningToken(ctx context.Context, userID, token string) error {
	if s.sec == nil {
		return errNoSecurityStore
	}
	if len(token) < 8 || token[:4] != "sgn_" {
		return domain.ErrInvalidPin
	}
	ok, err := s.sec.ConsumeSigningToken(ctx, userID, hashToken(token), s.now())
	if err != nil {
		return err
	}
	if !ok {
		return domain.ErrInvalidPin
	}
	return nil
}

// AuthorizeSigning is what the sign endpoints of other modules call: it accepts a signing token (preferred) or the PIN.
func (s *Service) AuthorizeSigning(ctx context.Context, userID, pin, token string) error {
	switch {
	case token != "":
		return s.ConsumeSigningToken(ctx, userID, token)
	case pin != "":
		return s.VerifySigningPin(ctx, userID, pin)
	}
	return domain.ErrInvalidPin
}

const base62 = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

func newSigningToken() (string, error) {
	b := make([]byte, 24)
	for i := range b {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(base62))))
		if err != nil {
			return "", fmt.Errorf("generate signing token: %w", err)
		}
		b[i] = base62[n.Int64()]
	}
	return "sgn_" + string(b), nil
}

// PurgeSecurity deletes old auth events (12 months), idle sessions and expired signing tokens.
func (s *Service) PurgeSecurity(ctx context.Context) (int, error) {
	if s.sec == nil {
		return 0, nil
	}
	n, err := s.sec.PurgeSecurity(ctx, s.now().Add(-domain.AuthEventRetention), s.now())
	if err != nil || s.tf == nil {
		return n, err
	}
	m, err := s.tf.PurgeTwoFactor(ctx, s.now())
	return n + m, err
}

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
