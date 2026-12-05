// Package authhttp exposes the auth module over HTTP and provides the authentication middleware.
package authhttp

import (
	"context"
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
	SwitchFacility(ctx context.Context, userID, refreshToken, facilityID string) (domain.TokenPair, error)
	Me(ctx context.Context, userID string) (domain.Me, error)
	UpdateProfile(ctx context.Context, userID, fullName, phone string) (domain.User, error)
	VerifyAccessToken(token string) (authctx.Principal, error)

	ForgotPassword(ctx context.Context, email string) (service.OTPSent, error)
	VerifyOTP(ctx context.Context, in service.VerifyInput) (service.VerifyResult, error)
	ResetPassword(ctx context.Context, token, newPassword string) error
	ChangePassword(ctx context.Context, userID, sessionID, current, newPassword string) error
	SendEmailVerification(ctx context.Context, userID string) (service.OTPSent, error)
	RequestEmailChange(ctx context.Context, userID, newEmail, password string) (service.OTPSent, error)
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

	protected := httpx.RequireAuth(h.auth.VerifyAccessToken)
	mux.Handle("POST /api/v1/auth/switch-facility", protected(http.HandlerFunc(h.switchFacility)))
	mux.Handle("POST /api/v1/auth/verify-otp", limited(h.verifyOTP))
	mux.Handle("POST /api/v1/auth/change-password", protected(http.HandlerFunc(h.changePassword)))
	mux.Handle("POST /api/v1/auth/email-verification/send", protected(http.HandlerFunc(h.sendEmailVerification)))
	mux.Handle("POST /api/v1/me/email/change-request", protected(http.HandlerFunc(h.requestEmailChange)))
	mux.Handle("GET /api/v1/me", protected(http.HandlerFunc(h.me)))
	mux.Handle("PUT /api/v1/me/profile", protected(http.HandlerFunc(h.updateProfile)))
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
	ID            string               `json:"id"`
	Email         string               `json:"email"`
	Phone         string               `json:"phone,omitempty"`
	PhoneVerified bool                 `json:"phone_verified"`
	EmailVerified bool                 `json:"email_verified"`
	FullName      string               `json:"full_name"`
	Memberships   []membershipResponse `json:"memberships"`
}

type profileRequest struct {
	FullName string `json:"full_name"`
	Phone    string `json:"phone"` // empty clears it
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
	pair, err := h.auth.SwitchFacility(r.Context(), p.UserID, req.RefreshToken, req.FacilityID)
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
	if _, err := h.auth.UpdateProfile(r.Context(), p.UserID, req.FullName, req.Phone); err != nil {
		writeError(w, r, err)
		return
	}
	me, err := h.auth.Me(r.Context(), p.UserID)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeMe(w, me)
}

func writeMe(w http.ResponseWriter, me domain.Me) {
	resp := meResponse{
		ID: me.User.ID, Email: me.User.Email, Phone: me.User.Phone, PhoneVerified: me.User.PhoneVerified, EmailVerified: me.User.EmailVerified,
		FullName:    me.User.FullName,
		Memberships: make([]membershipResponse, 0, len(me.Memberships)),
	}
	for _, m := range me.Memberships {
		resp.Memberships = append(resp.Memberships, toMembership(m))
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, resp)
}

type forgotPasswordRequest struct {
	Email string `json:"email"`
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
	Message            string `json:"message"`
	ResendAfterSeconds int    `json:"resend_after_seconds"`
}

func (h *Handler) forgotPassword(w http.ResponseWriter, r *http.Request) {
	var req forgotPasswordRequest
	if !decode(w, r, &req) {
		return
	}
	sent, err := h.auth.ForgotPassword(h.withClient(r), req.Email)
	writeSent(w, r, sent, err)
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
	httpx.JSON(w, http.StatusAccepted, otpSentResponse{Message: sent.Message, ResendAfterSeconds: sent.ResendAfterSeconds})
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
	case errors.Is(err, domain.ErrOTPInvalid):
		httpx.Error(w, http.StatusBadRequest, "otp_invalid", "Kode salah.")
	case errors.Is(err, domain.ErrOTPExpired):
		httpx.Error(w, http.StatusBadRequest, "otp_expired", "Kode sudah kedaluwarsa. Minta kode baru.")
	case errors.Is(err, domain.ErrOTPAttemptsExceeded):
		httpx.Error(w, http.StatusTooManyRequests, "otp_attempts_exceeded", "Terlalu banyak kode salah. Minta kode baru.")
	case errors.Is(err, domain.ErrResetTokenInvalid):
		httpx.Error(w, http.StatusBadRequest, "reset_token_invalid", "Tautan atau token reset tidak valid atau sudah dipakai.")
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
