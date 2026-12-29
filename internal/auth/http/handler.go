// Package authhttp exposes the auth module over HTTP and provides the authentication middleware.
package authhttp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/sangmul/medikmu-backend/internal/auth/domain"
	"github.com/sangmul/medikmu-backend/internal/auth/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// Auth is the subset of the auth service the HTTP layer needs.
type Auth interface {
	Register(ctx context.Context, in service.RegisterInput) (domain.TokenPair, error)
	SignIn(ctx context.Context, in service.LoginInput) (service.SignInResult, error)
	LoginTwoFactor(ctx context.Context, in service.LoginTwoFactorInput) (domain.TokenPair, string, error)
	Refresh(ctx context.Context, refreshToken string) (domain.TokenPair, error)
	Logout(ctx context.Context, refreshToken string) error
	SwitchFacilityAs(ctx context.Context, userID, refreshToken, facilityID, role string) (domain.TokenPair, error)
	Me(ctx context.Context, userID string) (domain.Me, error)
	UpdateAccount(ctx context.Context, userID string, in service.AccountUpdate) (domain.Me, error)
	VerifyAccessToken(token string) (authctx.Principal, error)

	ForgotPassword(ctx context.Context, email string) (service.OTPSent, error)
	VerifyOTP(ctx context.Context, in service.VerifyInput) (service.VerifyResult, error)
	ResetPassword(ctx context.Context, token, newPassword string) error
	ChangePassword(ctx context.Context, userID, sessionID, current, newPassword string) error
	VerifyPassword(ctx context.Context, who authctx.Principal, password string) error
	SendEmailVerification(ctx context.Context, userID string) (service.OTPSent, error)
	RequestEmailChange(ctx context.Context, userID, newEmail, password string) (service.OTPSent, error)

	RequestPhoneOTP(ctx context.Context, phone, purpose, userID string) (service.PhoneOTPSent, error)
	VerifyPhoneOTP(ctx context.Context, otpID, code, userID string) (service.PhoneVerifyResult, error)
	RegisterPhone(ctx context.Context, in service.RegisterPhoneInput) (domain.TokenPair, error)
}

// Handler serves the auth endpoints.
type Handler struct {
	auth  Auth
	limit func(http.Handler) http.Handler // applied to credential-guessing endpoints; nil = none
	// codeLimit is a stricter per-IP limit for endpoints that send e-mail (forgot-password); nil = none.
	codeLimit  func(http.Handler) http.Handler
	trustProxy bool
	sec        Security // nil: security-settings routes are not mounted
}

// Option customizes a Handler.
type Option func(*Handler)

// WithRateLimit wraps login, register and refresh (the endpoints attackers hammer) in mw.
func WithRateLimit(mw func(http.Handler) http.Handler) Option {
	return func(h *Handler) { h.limit = mw }
}

// WithCodeRateLimit wraps forgot-password (which sends e-mail) in mw.
func WithCodeRateLimit(mw func(http.Handler) http.Handler) Option {
	return func(h *Handler) { h.codeLimit = mw }
}

// WithTrustProxy reads the client IP for auth events from X-Forwarded-For. See httpx.ClientIP.
func WithTrustProxy(v bool) Option { return func(h *Handler) { h.trustProxy = v } }

// New returns a Handler.
func New(a Auth, opts ...Option) *Handler {
	h := &Handler{auth: a}
	for _, o := range opts {
		o(h)
	}
	return h
}

// Mount registers the auth routes.
func (h *Handler) Mount(mux *http.ServeMux) {
	limited := func(f http.HandlerFunc) http.Handler {
		if h.limit == nil {
			return f
		}
		return h.limit(f)
	}
	mux.Handle("POST /api/v1/auth/register", limited(h.register))
	mux.Handle("POST /api/v1/auth/login", limited(h.login))
	mux.Handle("POST /api/v1/auth/refresh", limited(h.refresh))
	mux.Handle("POST /api/v1/auth/login/2fa", limited(h.loginTwoFactor))
	mux.HandleFunc("POST /api/v1/auth/logout", h.logout)
	codeLimited := func(f http.HandlerFunc) http.Handler {
		if h.codeLimit == nil {
			return limited(f)
		}
		return h.codeLimit(limited(f))
	}
	mux.Handle("POST /api/v1/auth/forgot-password", codeLimited(h.forgotPassword))
	mux.Handle("POST /api/v1/auth/reset-password", limited(h.resetPassword))
	mux.Handle("POST /api/v1/auth/otp/request", codeLimited(h.requestPhoneOTP))
	mux.Handle("POST /api/v1/auth/otp/verify", limited(h.verifyPhoneOTP))
	mux.Handle("POST /api/v1/auth/register-phone", limited(h.registerPhone))
	mux.HandleFunc("POST /api/v1/auth/bpjs", func(w http.ResponseWriter, _ *http.Request) {
		httpx.Error(w, http.StatusNotImplemented, "not_implemented", "Masuk dengan BPJS belum tersedia.")
	})

	protected := httpx.RequireAuth(h.auth.VerifyAccessToken)
	mux.Handle("POST /api/v1/auth/switch-facility", protected(http.HandlerFunc(h.switchFacility)))
	mux.Handle("POST /api/v1/auth/verify-otp", limited(h.verifyOTP))
	mux.Handle("POST /api/v1/auth/verify-password", protected(limited(h.verifyPassword)))
	mux.Handle("POST /api/v1/auth/change-password", protected(http.HandlerFunc(h.changePassword)))
	mux.Handle("POST /api/v1/auth/email-verification/send", protected(http.HandlerFunc(h.sendEmailVerification)))
	mux.Handle("POST /api/v1/me/email/change-request", protected(http.HandlerFunc(h.requestEmailChange)))
	mux.Handle("GET /api/v1/me", protected(http.HandlerFunc(h.me)))
	mux.Handle("PUT /api/v1/me/profile", protected(http.HandlerFunc(h.updateProfile)))
	mux.Handle("POST /api/v1/me/phone/verify", protected(http.HandlerFunc(h.startPhoneVerification)))
	h.mountSecurity(mux, protected)
}

// --- request / response bodies (mirror api/openapi.yaml) ---

type registerRequest struct {
	Email    string `json:"email"`
	Phone    string `json:"phone"`
	Password string `json:"password"`
	FullName string `json:"full_name"`
}

type loginRequest struct {
	Email       string `json:"email"`
	Password    string `json:"password"`
	DeviceToken string `json:"device_token"`
}

type loginTwoFactorRequest struct {
	ChallengeToken string `json:"challenge_token"`
	Code           string `json:"code"`
	RememberDevice bool   `json:"remember_device"`
}

type refreshRequest struct {
	RefreshToken string `json:"refresh_token"`
}

type switchFacilityRequest struct {
	RefreshToken string `json:"refresh_token"`
	FacilityID   string `json:"facility_id"` // empty = personal context
	Role         string `json:"role"`        // which of the user's roles in the facility to act as; empty = the default
}

type tokenPairResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
}

type membershipResponse struct {
	FacilityID         string  `json:"facility_id"`
	Role               string  `json:"role"`
	FacilityName       string  `json:"facility_name"`
	FacilityKind       string  `json:"facility_kind"`
	ClinicClass        *string `json:"clinic_class"`
	VerificationStatus string  `json:"verification_status"`
	JoinedAt           string  `json:"joined_at"`
}

type meResponse struct {
	ID               string               `json:"id"`
	Email            *string              `json:"email"` // null for an account created by phone without an e-mail
	Phone            string               `json:"phone,omitempty"`
	PhoneVerified    bool                 `json:"phone_verified"`
	EmailVerified    bool                 `json:"email_verified"`
	HasPassword      bool                 `json:"has_password"`
	FullName         string               `json:"full_name"`
	Locale           string               `json:"locale"`
	AvatarFileID     *string              `json:"avatar_file_id"`
	AvatarURL        *string              `json:"avatar_url"`
	CreatedAt        string               `json:"created_at"`
	ActiveFacilityID *string              `json:"active_facility_id"`
	ActiveRole       *string              `json:"active_role"`
	Memberships      []membershipResponse `json:"memberships"`
}

type profileRequest struct {
	FullName     string          `json:"full_name"`
	Phone        string          `json:"phone"`          // empty clears it
	AvatarFileID json.RawMessage `json:"avatar_file_id"` // absent keeps, null removes, a uuid sets
	Locale       string          `json:"locale"`
}

// --- handlers ---

func (h *Handler) register(w http.ResponseWriter, r *http.Request) {
	var req registerRequest
	if !decode(w, r, &req) {
		return
	}
	pair, err := h.auth.Register(r.Context(), service.RegisterInput{
		Email: req.Email, Phone: req.Phone, Password: req.Password, FullName: req.FullName,
	})
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePair(w, http.StatusCreated, pair)
}

func (h *Handler) login(w http.ResponseWriter, r *http.Request) {
	var req loginRequest
	if !decode(w, r, &req) {
		return
	}
	res, err := h.auth.SignIn(h.withClient(r), service.LoginInput{Email: req.Email, Password: req.Password, DeviceToken: req.DeviceToken})
	if err != nil {
		writeError(w, r, err)
		return
	}
	if res.Challenge != nil {
		noStore(w)
		httpx.JSON(w, http.StatusOK, map[string]any{"two_factor_required": true, "challenge_token": res.Challenge.Token,
			"expires_in": res.Challenge.ExpiresIn, "methods": res.Challenge.Methods})
		return
	}
	writePair(w, http.StatusOK, *res.Pair)
}

func (h *Handler) loginTwoFactor(w http.ResponseWriter, r *http.Request) {
	var req loginTwoFactorRequest
	if !decode(w, r, &req) {
		return
	}
	pair, device, err := h.auth.LoginTwoFactor(h.withClient(r), service.LoginTwoFactorInput{ChallengeToken: req.ChallengeToken, Code: req.Code, RememberDevice: req.RememberDevice})
	if err != nil {
		writeError(w, r, err)
		return
	}
	noStore(w)
	resp := map[string]any{"access_token": pair.AccessToken, "refresh_token": pair.RefreshToken, "expires_in": pair.ExpiresIn}
	if device != "" {
		resp["device_token"] = device
	}
	httpx.JSON(w, http.StatusOK, resp)
}

func (h *Handler) refresh(w http.ResponseWriter, r *http.Request) {
	var req refreshRequest
	if !decode(w, r, &req) {
		return
	}
	pair, err := h.auth.Refresh(r.Context(), req.RefreshToken)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePair(w, http.StatusOK, pair)
}

func (h *Handler) logout(w http.ResponseWriter, r *http.Request) {
	var req refreshRequest
	if !decode(w, r, &req) {
		return
	}
	if err := h.auth.Logout(r.Context(), req.RefreshToken); err != nil {
		writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) switchFacility(w http.ResponseWriter, r *http.Request) {
	var req switchFacilityRequest
	if !decode(w, r, &req) {
		return
	}
	p, _ := authctx.From(r.Context())
	pair, err := h.auth.SwitchFacilityAs(r.Context(), p.UserID, req.RefreshToken, req.FacilityID, req.Role)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePair(w, http.StatusOK, pair)
}

func (h *Handler) me(w http.ResponseWriter, r *http.Request) {
	p, _ := authctx.From(r.Context())
	me, err := h.auth.Me(r.Context(), p.UserID)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeMe(w, me)
}

func (h *Handler) updateProfile(w http.ResponseWriter, r *http.Request) {
	p, _ := authctx.From(r.Context())
	var req profileRequest
	if !decode(w, r, &req) {
		return
	}
	in := service.AccountUpdate{FullName: req.FullName, Phone: req.Phone, Locale: req.Locale}
	if req.AvatarFileID != nil {
		in.AvatarSet = true
		if string(req.AvatarFileID) != "null" {
			if err := json.Unmarshal(req.AvatarFileID, &in.AvatarFileID); err != nil || in.AvatarFileID == "" {
				httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.",
					map[string]string{"avatar_file_id": "id berkas tidak valid"})
				return
			}
		}
	}
	me, err := h.auth.UpdateAccount(h.withClient(r), p.UserID, in)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeMe(w, me)
}

func writeMe(w http.ResponseWriter, me domain.Me) {
	resp := meResponse{
		ID: me.User.ID, Phone: me.User.Phone, PhoneVerified: me.User.PhoneVerified, EmailVerified: me.User.EmailVerified,
		HasPassword: me.User.PasswordHash != "", FullName: me.User.FullName, Locale: me.User.Locale,
		CreatedAt:   me.User.CreatedAt.UTC().Format(time.RFC3339),
		Memberships: make([]membershipResponse, 0, len(me.Memberships)),
	}
	if resp.Locale == "" {
		resp.Locale = "id"
	}
	if me.User.Email != "" {
		resp.Email = &me.User.Email
	}
	if me.User.AvatarFileID != "" {
		resp.AvatarFileID = &me.User.AvatarFileID
	}
	if me.AvatarURL != "" {
		resp.AvatarURL = &me.AvatarURL
	}
	if me.ActiveFacilityID != "" {
		resp.ActiveFacilityID, resp.ActiveRole = &me.ActiveFacilityID, &me.ActiveRole
	}
	for _, m := range me.Memberships {
		resp.Memberships = append(resp.Memberships, toMembership(m))
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, resp)
}

type forgotPasswordRequest struct {
	Email string `json:"email"`
	Phone string `json:"phone"`
}

type verifyOTPRequest struct {
	Purpose string `json:"purpose"`
	Email   string `json:"email"`
	Code    string `json:"code"`
}

type resetPasswordRequest struct {
	ResetToken  string `json:"reset_token"`
	NewPassword string `json:"new_password"`
}

type changePasswordRequest struct {
	CurrentPassword string `json:"current_password"`
	NewPassword     string `json:"new_password"`
}

type emailChangeRequest struct {
	NewEmail string `json:"new_email"`
	Password string `json:"password"`
}

type otpSentResponse struct {
	Sent               bool   `json:"sent"`
	Message            string `json:"message"`
	ResendAfterSeconds int    `json:"resend_after_seconds"`
}

func (h *Handler) forgotPassword(w http.ResponseWriter, r *http.Request) {
	var req forgotPasswordRequest
	if !decode(w, r, &req) {
		return
	}
	if (req.Email == "") == (req.Phone == "") {
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.",
			map[string]string{"email": "isi salah satu: email atau phone"})
		return
	}
	if req.Phone != "" {
		sent, err := h.auth.RequestPhoneOTP(h.withClient(r), req.Phone, service.PhoneResetPwd, "")
		writePhoneSent(w, r, sent, err)
		return
	}
	sent, err := h.auth.ForgotPassword(h.withClient(r), req.Email)
	writeSent(w, r, sent, err)
}

type phoneOTPRequest struct {
	Phone   string `json:"phone"`
	Purpose string `json:"purpose"`
}

type phoneVerifyRequest struct {
	OTPID string `json:"otp_id"`
	Code  string `json:"code"`
}

type registerPhoneRequest struct {
	RegistrationToken string `json:"registration_token"`
	FullName          string `json:"full_name"`
	Email             string `json:"email"`
	Consent           bool   `json:"consent"`
}

func (h *Handler) requestPhoneOTP(w http.ResponseWriter, r *http.Request) {
	var req phoneOTPRequest
	if !decode(w, r, &req) {
		return
	}
	userID := ""
	if req.Purpose == service.PhoneVerifyNumber {
		p, err := httpx.PrincipalFromRequest(r, h.auth.VerifyAccessToken)
		if err != nil {
			httpx.Error(w, http.StatusUnauthorized, "unauthorized", "Silakan masuk terlebih dahulu.")
			return
		}
		userID = p.UserID
	}
	sent, err := h.auth.RequestPhoneOTP(h.withClient(r), req.Phone, req.Purpose, userID)
	writePhoneSent(w, r, sent, err)
}

func (h *Handler) startPhoneVerification(w http.ResponseWriter, r *http.Request) {
	var req struct{}
	if !decode(w, r, &req) {
		return
	}
	p, _ := authctx.From(r.Context())
	sent, err := h.auth.RequestPhoneOTP(h.withClient(r), "", service.PhoneVerifyNumber, p.UserID)
	writePhoneSent(w, r, sent, err)
}

func (h *Handler) verifyPhoneOTP(w http.ResponseWriter, r *http.Request) {
	var req phoneVerifyRequest
	if !decode(w, r, &req) {
		return
	}
	userID := "" // only verify_phone codes need the bearer; a bad token there is a 401 from the service
	if p, err := httpx.PrincipalFromRequest(r, h.auth.VerifyAccessToken); err == nil {
		userID = p.UserID
	}
	res, err := h.auth.VerifyPhoneOTP(h.withClient(r), req.OTPID, req.Code, userID)
	if err != nil {
		writeError(w, r, err)
		return
	}
	noStore(w)
	switch res.Kind {
	case service.PhoneKindSignedIn:
		httpx.JSON(w, http.StatusOK, map[string]any{"access_token": res.Pair.AccessToken, "refresh_token": res.Pair.RefreshToken,
			"expires_in": res.Pair.ExpiresIn, "is_new_account": false})
	case service.PhoneKindChallenge:
		httpx.JSON(w, http.StatusOK, map[string]any{"two_factor_required": true, "challenge_token": res.Challenge.Token,
			"expires_in": res.Challenge.ExpiresIn, "methods": res.Challenge.Methods})
	case service.PhoneKindRegistration:
		httpx.JSON(w, http.StatusOK, map[string]any{"is_new_account": true, "registration_token": res.RegistrationToken,
			"expires_in": res.ExpiresIn, "phone": res.Phone})
	case service.PhoneKindReset:
		httpx.JSON(w, http.StatusOK, map[string]any{"reset_token": res.ResetToken, "expires_in": res.ExpiresIn})
	default:
		httpx.JSON(w, http.StatusOK, map[string]any{"phone_verified": true})
	}
}

func (h *Handler) registerPhone(w http.ResponseWriter, r *http.Request) {
	var req registerPhoneRequest
	if !decode(w, r, &req) {
		return
	}
	pair, err := h.auth.RegisterPhone(h.withClient(r), service.RegisterPhoneInput{
		Token: req.RegistrationToken, FullName: req.FullName, Email: req.Email, Consent: req.Consent,
	})
	if err != nil {
		writeError(w, r, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusCreated, map[string]any{"access_token": pair.AccessToken, "refresh_token": pair.RefreshToken,
		"expires_in": pair.ExpiresIn, "is_new_account": true})
}

func writePhoneSent(w http.ResponseWriter, r *http.Request, sent service.PhoneOTPSent, err error) {
	if err != nil {
		writeError(w, r, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusAccepted, map[string]any{"sent": true, "otp_id": sent.OTPID, "expires_in": sent.ExpiresIn,
		"resend_after": sent.ResendAfter, "channel": "sms"})
}

func (h *Handler) verifyOTP(w http.ResponseWriter, r *http.Request) {
	var req verifyOTPRequest
	if !decode(w, r, &req) {
		return
	}
	in := service.VerifyInput{Purpose: req.Purpose, Email: req.Email, Code: req.Code}
	switch req.Purpose {
	case domain.PurposePasswordReset:
	case domain.PurposeEmailVerification, domain.PurposeEmailChange:
		// The other purposes act on the caller's own account, so they need a valid access token.
		p, err := httpx.PrincipalFromRequest(r, h.auth.VerifyAccessToken)
		if err != nil {
			httpx.Error(w, http.StatusUnauthorized, "unauthorized", "Silakan masuk terlebih dahulu.")
			return
		}
		in.UserID = p.UserID
	}
	res, err := h.auth.VerifyOTP(h.withClient(r), in)
	if err != nil {
		writeError(w, r, err)
		return
	}
	noStore(w)
	switch res.Purpose {
	case domain.PurposePasswordReset:
		httpx.JSON(w, http.StatusOK, map[string]any{"purpose": res.Purpose, "reset_token": res.ResetToken, "expires_in": res.ExpiresIn})
	case domain.PurposeEmailChange:
		httpx.JSON(w, http.StatusOK, map[string]any{"purpose": res.Purpose, "email_verified": true, "email": res.Email})
	default:
		httpx.JSON(w, http.StatusOK, map[string]any{"purpose": res.Purpose, "email_verified": res.EmailVerified})
	}
}

func (h *Handler) resetPassword(w http.ResponseWriter, r *http.Request) {
	var req resetPasswordRequest
	if !decode(w, r, &req) {
		return
	}
	if err := h.auth.ResetPassword(h.withClient(r), req.ResetToken, req.NewPassword); err != nil {
		writeError(w, r, err)
		return
	}
	noStore(w)
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) changePassword(w http.ResponseWriter, r *http.Request) {
	p, _ := authctx.From(r.Context())
	var req changePasswordRequest
	if !decode(w, r, &req) {
		return
	}
	if err := h.auth.ChangePassword(h.withClient(r), p.UserID, p.SessionID, req.CurrentPassword, req.NewPassword); err != nil {
		writeError(w, r, err)
		return
	}
	noStore(w)
	w.WriteHeader(http.StatusNoContent)
}

type verifyPasswordRequest struct {
	Password string `json:"password"`
}

func (h *Handler) verifyPassword(w http.ResponseWriter, r *http.Request) {
	p, _ := authctx.From(r.Context())
	var req verifyPasswordRequest
	if !decode(w, r, &req) {
		return
	}
	if err := h.auth.VerifyPassword(h.withClient(r), p, req.Password); err != nil {
		writeError(w, r, err)
		return
	}
	noStore(w)
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) sendEmailVerification(w http.ResponseWriter, r *http.Request) {
	p, _ := authctx.From(r.Context())
	sent, err := h.auth.SendEmailVerification(h.withClient(r), p.UserID)
	writeSent(w, r, sent, err)
}

func (h *Handler) requestEmailChange(w http.ResponseWriter, r *http.Request) {
	p, _ := authctx.From(r.Context())
	var req emailChangeRequest
	if !decode(w, r, &req) {
		return
	}
	sent, err := h.auth.RequestEmailChange(h.withClient(r), p.UserID, req.NewEmail, req.Password)
	writeSent(w, r, sent, err)
}

// --- helpers ---

// withClient returns the request context carrying the caller's IP and user agent, for auth events.
func (h *Handler) withClient(r *http.Request) context.Context {
	ua := r.UserAgent()
	if len(ua) > 255 {
		ua = ua[:255]
	}
	return domain.WithClient(r.Context(), domain.ClientInfo{IP: httpx.ClientIP(r, h.trustProxy), UserAgent: ua,
		DeviceName: r.Header.Get("X-Device-Name"), Platform: r.Header.Get("X-Platform")})
}

func writeSent(w http.ResponseWriter, r *http.Request, sent service.OTPSent, err error) {
	if err != nil {
		writeError(w, r, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusAccepted, otpSentResponse{Sent: true, Message: sent.Message, ResendAfterSeconds: sent.ResendAfterSeconds})
}

func decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	if err := httpx.DecodeJSON(w, r, dst); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return false
	}
	return true
}

func writePair(w http.ResponseWriter, status int, p domain.TokenPair) {
	noStore(w)
	httpx.JSON(w, status, tokenPairResponse{AccessToken: p.AccessToken, RefreshToken: p.RefreshToken, ExpiresIn: p.ExpiresIn})
}

// noStore keeps tokens and account data out of shared caches.
func noStore(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
}

// writeError maps domain errors to the standard error envelope. Unknown errors are logged and returned as 500
// without detail.
func writeError(w http.ResponseWriter, r *http.Request, err error) {
	var ve *domain.ValidationError
	var rl *domain.RateLimitError
	if writeSecurityError(w, err) {
		return
	}
	switch {
	case errors.As(err, &ve):
		code, msg := "validation_failed", "Data tidak valid."
		if ve.Code != "" {
			code = ve.Code
		}
		if code == "weak_password" {
			msg = "Kata sandi tidak memenuhi syarat."
		}
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, code, msg, ve.Fields)
	case errors.As(err, &rl):
		secs := int(math.Ceil(rl.RetryAfter.Seconds()))
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		if rl.Code == "too_many_attempts" {
			mins := max(1, int(math.Ceil(rl.RetryAfter.Minutes())))
			httpx.ErrorDetails(w, http.StatusTooManyRequests, rl.Code,
				fmt.Sprintf("Terlalu banyak percobaan. Coba lagi dalam %d menit.", mins),
				map[string]string{"retry_after_seconds": strconv.Itoa(secs)})
		} else {
			httpx.Error(w, http.StatusTooManyRequests, rl.Code, "Terlalu banyak permintaan. Coba lagi nanti.")
		}
	case errors.Is(err, domain.ErrWrongPassword):
		httpx.Error(w, http.StatusForbidden, "invalid_credentials", "Kata sandi saat ini salah.")
	case errors.Is(err, domain.ErrPasswordInvalid):
		httpx.Error(w, http.StatusForbidden, "password_invalid", "Kata sandi salah.")
	case errors.Is(err, domain.ErrOTPInvalid):
		httpx.Error(w, http.StatusBadRequest, "otp_invalid", "Kode salah.")
	case errors.Is(err, domain.ErrOTPExpired):
		httpx.Error(w, http.StatusBadRequest, "otp_expired", "Kode sudah kedaluwarsa. Minta kode baru.")
	case errors.Is(err, domain.ErrOTPAttemptsExceeded):
		httpx.Error(w, http.StatusTooManyRequests, "otp_attempts_exceeded", "Terlalu banyak kode salah. Minta kode baru.")
	case errors.Is(err, domain.ErrResetTokenInvalid):
		httpx.Error(w, http.StatusBadRequest, "reset_token_invalid", "Tautan atau token reset tidak valid atau sudah dipakai.")
	case errors.Is(err, domain.ErrRegistrationTokenInvalid):
		httpx.Error(w, http.StatusBadRequest, "registration_token_invalid", "Token pendaftaran tidak valid atau sudah dipakai. Minta kode baru.")
	case errors.Is(err, domain.ErrPhoneMissing):
		httpx.Error(w, http.StatusConflict, "phone_missing", "Akun belum memiliki nomor telepon.")
	case errors.Is(err, domain.ErrPhoneAlreadyVerified):
		httpx.Error(w, http.StatusConflict, "phone_already_verified", "Nomor telepon sudah terverifikasi.")
	case errors.Is(err, domain.ErrSMSUnavailable):
		httpx.Error(w, http.StatusServiceUnavailable, "sms_unavailable", "Pengiriman SMS belum tersedia. Gunakan email.")
	case errors.Is(err, domain.ErrFileNotFound):
		httpx.Error(w, http.StatusNotFound, "file_not_found", "Berkas tidak ditemukan.")
	case errors.Is(err, domain.ErrEmailAlreadyVerified):
		httpx.Error(w, http.StatusConflict, "email_already_verified", "Email sudah terverifikasi.")
	case errors.Is(err, domain.ErrEmailTaken):
		httpx.Error(w, http.StatusConflict, "email_taken", "Email sudah terdaftar.")
	case errors.Is(err, domain.ErrPhoneTaken):
		httpx.Error(w, http.StatusConflict, "phone_taken", "Nomor telepon sudah terdaftar.")
	case errors.Is(err, domain.ErrInvalidCredentials):
		httpx.Error(w, http.StatusUnauthorized, "invalid_credentials", "Email atau kata sandi salah.")
	case errors.Is(err, domain.ErrInvalidToken), errors.Is(err, domain.ErrNotFound):
		httpx.Error(w, http.StatusUnauthorized, "invalid_token", "Sesi tidak valid atau sudah berakhir. Silakan masuk lagi.")
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Anda tidak memiliki akses.")
	default:
		slog.Error("auth request failed", "error", err, "path", r.URL.Path)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Terjadi kesalahan pada server.")
	}
}

func toMembership(m domain.Membership) membershipResponse {
	r := membershipResponse{FacilityID: m.FacilityID, Role: m.Role, FacilityName: m.FacilityName, FacilityKind: m.FacilityKind,
		VerificationStatus: m.VerificationStatus, JoinedAt: m.JoinedAt.UTC().Format(time.RFC3339)}
	if m.ClinicClass != "" {
		r.ClinicClass = &m.ClinicClass
	}
	return r
}
