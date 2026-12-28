package authhttp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/sangmul/medikmu-backend/internal/auth/domain"
	"github.com/sangmul/medikmu-backend/internal/auth/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// Security is the part of the auth service behind the security-settings endpoints.
type Security interface {
	Sessions(ctx context.Context, who authctx.Principal) ([]service.SessionView, error)
	RevokeSession(ctx context.Context, who authctx.Principal, id string) error
	RevokeOtherSessions(ctx context.Context, who authctx.Principal) (int, error)
	Activity(ctx context.Context, who authctx.Principal, limit int, after *domain.EventCursor) (service.Activity, error)
	Security(ctx context.Context, who authctx.Principal) (domain.SecurityState, error)
	UpdateSecurity(ctx context.Context, who authctx.Principal, p domain.SecurityPrefs) (domain.SecurityState, error)
	SetSigningPin(ctx context.Context, who authctx.Principal, newPin, currentPassword string) error
	VerifySigningPinFor(ctx context.Context, who authctx.Principal, pin string) (string, int, error)

	SetupTwoFactor(ctx context.Context, who authctx.Principal, password string) (service.TwoFactorSetup, error)
	EnableTwoFactor(ctx context.Context, who authctx.Principal, code string) ([]string, error)
	TwoFactorStatus(ctx context.Context, who authctx.Principal) (service.TwoFactorStatus, error)
	RegenerateBackupCodes(ctx context.Context, who authctx.Principal, password string) ([]string, error)
	DisableTwoFactor(ctx context.Context, who authctx.Principal, password, code string) error
}

// WithSecurity mounts the security-settings endpoints (/me/sessions, /me/security, /me/signing-pin).
func WithSecurity(s Security) Option { return func(h *Handler) { h.sec = s } }

func (h *Handler) mountSecurity(mux *http.ServeMux, protected func(http.Handler) http.Handler) {
	if h.sec == nil {
		return
	}
	for pattern, f := range map[string]http.HandlerFunc{
		"GET /api/v1/me/sessions":                   h.listSessions,
		"DELETE /api/v1/me/sessions/{id}":           h.revokeSession,
		"POST /api/v1/me/sessions/revoke-others":    h.revokeOthers,
		"GET /api/v1/me/security/activity":          h.securityActivity,
		"GET /api/v1/me/security":                   h.getSecurity,
		"PUT /api/v1/me/security":                   h.putSecurity,
		"PUT /api/v1/me/signing-pin":                h.setSigningPin,
		"POST /api/v1/me/signing-pin/verify":        h.verifySigningPin,
		"GET /api/v1/me/security/2fa":               h.twoFactorStatus,
		"POST /api/v1/me/security/2fa/setup":        h.twoFactorSetup,
		"POST /api/v1/me/security/2fa/enable":       h.twoFactorEnable,
		"POST /api/v1/me/security/2fa/backup-codes": h.twoFactorBackupCodes,
		"DELETE /api/v1/me/security/2fa":            h.twoFactorDisable,
	} {
		mux.Handle(pattern, protected(f))
	}
}

type sessionResponse struct {
	ID             string  `json:"id"`
	DeviceName     string  `json:"device_name"`
	Platform       string  `json:"platform"`
	IP             string  `json:"ip"`
	ApproxLocation *string `json:"approx_location"`
	FacilityID     *string `json:"facility_id"`
	LastActiveAt   string  `json:"last_active_at"`
	CreatedAt      string  `json:"created_at"`
	Current        bool    `json:"current"`
}

func (h *Handler) listSessions(w http.ResponseWriter, r *http.Request) {
	p, _ := authctx.From(r.Context())
	list, err := h.sec.Sessions(r.Context(), p)
	if err != nil {
		writeError(w, r, err)
		return
	}
	out := make([]sessionResponse, 0, len(list))
	for _, s := range list {
		resp := sessionResponse{ID: s.ID, DeviceName: s.DeviceName, Platform: s.Platform, IP: s.IP,
			LastActiveAt: s.LastActiveAt.UTC().Format(time.RFC3339), CreatedAt: s.CreatedAt.UTC().Format(time.RFC3339), Current: s.Current}
		if s.FacilityID != "" {
			resp.FacilityID = &s.FacilityID
		}
		out = append(out, resp)
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{"data": out})
}

func (h *Handler) revokeSession(w http.ResponseWriter, r *http.Request) {
	p, _ := authctx.From(r.Context())
	if err := h.sec.RevokeSession(h.withClient(r), p, r.PathValue("id")); err != nil {
		writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) revokeOthers(w http.ResponseWriter, r *http.Request) {
	p, _ := authctx.From(r.Context())
	var req struct{}
	if !decode(w, r, &req) {
		return
	}
	n, err := h.sec.RevokeOtherSessions(h.withClient(r), p)
	if err != nil {
		writeError(w, r, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]int{"revoked": n})
}

type eventResponse struct {
	ID             string  `json:"id"`
	Kind           string  `json:"kind"`
	OK             bool    `json:"ok"`
	DeviceName     string  `json:"device_name"`
	ApproxLocation *string `json:"approx_location"`
	At             string  `json:"at"`
}

type cursorJSON struct {
	At time.Time `json:"a"`
	ID string    `json:"i"`
}

func encodeEventCursor(c *domain.EventCursor) *string {
	if c == nil {
		return nil
	}
	b, _ := json.Marshal(cursorJSON{c.At, c.ID})
	s := base64.RawURLEncoding.EncodeToString(b)
	return &s
}

func decodeEventCursor(s string) (*domain.EventCursor, error) {
	if s == "" {
		return nil, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	var c cursorJSON
	if err := json.Unmarshal(b, &c); err != nil || c.ID == "" {
		return nil, errors.New("bad cursor")
	}
	return &domain.EventCursor{At: c.At, ID: c.ID}, nil
}

func (h *Handler) securityActivity(w http.ResponseWriter, r *http.Request) {
	p, _ := authctx.From(r.Context())
	limit := 0
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			n = -1
		}
		limit = n
	}
	after, err := decodeEventCursor(r.URL.Query().Get("cursor"))
	if err != nil {
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", map[string]string{"cursor": "tidak valid"})
		return
	}
	a, err := h.sec.Activity(r.Context(), p, limit, after)
	if err != nil {
		writeError(w, r, err)
		return
	}
	toResp := func(e service.ActivityItem) eventResponse {
		return eventResponse{ID: e.ID, Kind: e.Kind, OK: e.OK, DeviceName: e.DeviceName, At: e.At.UTC().Format(time.RFC3339)}
	}
	data := make([]eventResponse, 0, len(a.Events))
	for _, e := range a.Events {
		data = append(data, toResp(e))
	}
	var alert any
	if a.LatestFailed != nil {
		alert = map[string]any{"id": a.LatestFailed.ID, "at": a.LatestFailed.At.UTC().Format(time.RFC3339), "approx_location": nil}
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{"data": data, "next_cursor": encodeEventCursor(a.Next), "latest_failed_alert": alert})
}

type securityBody struct {
	AutoLockMinutes   *int  `json:"auto_lock_minutes"`
	PinOnLabReview    *bool `json:"pin_on_lab_review"`
	FailedSigninAlert *bool `json:"failed_signin_alert"`
	SMSBackup         *bool `json:"sms_backup"`
	// Read-only fields may be echoed back; they are ignored.
	SigningPinSet     *bool   `json:"signing_pin_set,omitempty"`
	PasswordChangedAt *string `json:"password_changed_at,omitempty"`
	TwoStepEnabled    *bool   `json:"two_step_enabled,omitempty"`
}

func securityResponse(st domain.SecurityState) map[string]any {
	var changed *string
	if st.PasswordChangedAt != nil {
		s := st.PasswordChangedAt.UTC().Format(time.RFC3339)
		changed = &s
	}
	return map[string]any{"auto_lock_minutes": st.AutoLockMinutes, "pin_on_lab_review": st.PinOnLabReview,
		"failed_signin_alert": st.FailedSigninAlert, "sms_backup": st.SMSBackup, "signing_pin_set": st.SigningPinSet,
		"password_changed_at": changed, "two_step_enabled": st.TwoStepEnabled}
}

func (h *Handler) getSecurity(w http.ResponseWriter, r *http.Request) {
	p, _ := authctx.From(r.Context())
	st, err := h.sec.Security(r.Context(), p)
	if err != nil {
		writeError(w, r, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, securityResponse(st))
}

func (h *Handler) putSecurity(w http.ResponseWriter, r *http.Request) {
	p, _ := authctx.From(r.Context())
	var req securityBody
	if !decode(w, r, &req) {
		return
	}
	missing := map[string]string{}
	if req.AutoLockMinutes == nil {
		missing["auto_lock_minutes"] = "wajib diisi"
	}
	if req.PinOnLabReview == nil {
		missing["pin_on_lab_review"] = "wajib diisi"
	}
	if req.FailedSigninAlert == nil {
		missing["failed_signin_alert"] = "wajib diisi"
	}
	if req.SMSBackup == nil {
		missing["sms_backup"] = "wajib diisi"
	}
	if len(missing) > 0 {
		writeError(w, r, &domain.ValidationError{Fields: missing})
		return
	}
	st, err := h.sec.UpdateSecurity(h.withClient(r), p, domain.SecurityPrefs{AutoLockMinutes: *req.AutoLockMinutes,
		PinOnLabReview: *req.PinOnLabReview, FailedSigninAlert: *req.FailedSigninAlert, SMSBackup: *req.SMSBackup})
	if err != nil {
		writeError(w, r, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, securityResponse(st))
}

func (h *Handler) setSigningPin(w http.ResponseWriter, r *http.Request) {
	p, _ := authctx.From(r.Context())
	var req struct {
		NewPin          string `json:"new_pin"`
		CurrentPassword string `json:"current_password"`
	}
	if !decode(w, r, &req) {
		return
	}
	if err := h.sec.SetSigningPin(h.withClient(r), p, req.NewPin, req.CurrentPassword); err != nil {
		writeError(w, r, err)
		return
	}
	noStore(w)
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) verifySigningPin(w http.ResponseWriter, r *http.Request) {
	p, _ := authctx.From(r.Context())
	var req struct {
		Pin string `json:"pin"`
	}
	if !decode(w, r, &req) {
		return
	}
	tok, ttl, err := h.sec.VerifySigningPinFor(h.withClient(r), p, req.Pin)
	if err != nil {
		writeError(w, r, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{"signing_token": tok, "expires_in": ttl})
}

func (h *Handler) twoFactorStatus(w http.ResponseWriter, r *http.Request) {
	p, _ := authctx.From(r.Context())
	st, err := h.sec.TwoFactorStatus(r.Context(), p)
	if err != nil {
		writeError(w, r, err)
		return
	}
	var enabledAt, method any
	if st.Enabled {
		method = domain.TwoFactorMethodApp
		if st.EnabledAt != nil {
			enabledAt = st.EnabledAt.UTC().Format(time.RFC3339)
		}
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{"enabled": st.Enabled, "enabled_at": enabledAt,
		"backup_codes_remaining": st.BackupCodesRemaining, "method": method})
}

func (h *Handler) twoFactorSetup(w http.ResponseWriter, r *http.Request) {
	p, _ := authctx.From(r.Context())
	var req struct {
		Password string `json:"password"`
	}
	if !decode(w, r, &req) {
		return
	}
	out, err := h.sec.SetupTwoFactor(h.withClient(r), p, req.Password)
	if err != nil {
		writeError(w, r, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{"secret": out.Secret, "otpauth_uri": out.URI, "expires_in": out.ExpiresIn})
}

func (h *Handler) twoFactorEnable(w http.ResponseWriter, r *http.Request) {
	p, _ := authctx.From(r.Context())
	var req struct {
		Code string `json:"code"`
	}
	if !decode(w, r, &req) {
		return
	}
	codes, err := h.sec.EnableTwoFactor(h.withClient(r), p, req.Code)
	if err != nil {
		writeError(w, r, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{"enabled": true, "backup_codes": codes})
}

func (h *Handler) twoFactorBackupCodes(w http.ResponseWriter, r *http.Request) {
	p, _ := authctx.From(r.Context())
	var req struct {
		Password string `json:"password"`
	}
	if !decode(w, r, &req) {
		return
	}
	codes, err := h.sec.RegenerateBackupCodes(h.withClient(r), p, req.Password)
	if err != nil {
		writeError(w, r, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{"enabled": true, "backup_codes": codes})
}

func (h *Handler) twoFactorDisable(w http.ResponseWriter, r *http.Request) {
	p, _ := authctx.From(r.Context())
	var req struct {
		Password string `json:"password"`
		Code     string `json:"code"`
	}
	if !decode(w, r, &req) {
		return
	}
	if err := h.sec.DisableTwoFactor(h.withClient(r), p, req.Password, req.Code); err != nil {
		writeError(w, r, err)
		return
	}
	noStore(w)
	w.WriteHeader(http.StatusNoContent)
}

// writeSecurityError maps the security errors; it reports whether it handled err.
func writeSecurityError(w http.ResponseWriter, err error) bool {
	var locked *domain.SigningLockedError
	switch {
	case errors.As(err, &locked):
		secs := int(math.Ceil(locked.RetryAfter.Seconds()))
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		httpx.ErrorDetails(w, http.StatusLocked, "signing_locked", "Penandatanganan dikunci sementara karena terlalu banyak PIN salah.",
			map[string]string{"retry_after_seconds": strconv.Itoa(secs)})
	case errors.Is(err, domain.ErrSigningRoleRequired):
		httpx.Error(w, http.StatusForbidden, "signing_role_required", "PIN penandatanganan hanya untuk dokter, perawat, atau apoteker. Beralih ke peran dokter terlebih dahulu.")
	case errors.Is(err, domain.ErrSessionNotFound):
		httpx.Error(w, http.StatusNotFound, "session_not_found", "Sesi tidak ditemukan.")
	case errors.Is(err, domain.ErrInvalidPin):
		httpx.Error(w, http.StatusForbidden, "invalid_pin", "PIN salah.")
	case errors.Is(err, domain.ErrTwoStepAlreadyEnabled):
		httpx.Error(w, http.StatusConflict, "two_step_already_enabled", "Verifikasi dua langkah sudah aktif.")
	case errors.Is(err, domain.ErrTwoStepSetupMissing):
		httpx.Error(w, http.StatusConflict, "two_step_setup_missing", "Pengaturan belum dimulai atau sudah kedaluwarsa. Mulai lagi.")
	case errors.Is(err, domain.ErrTwoStepNotEnabled):
		httpx.Error(w, http.StatusConflict, "two_step_not_enabled", "Verifikasi dua langkah belum aktif.")
	case errors.Is(err, domain.ErrChallengeExpired):
		httpx.Error(w, http.StatusBadRequest, "challenge_expired", "Sesi verifikasi sudah berakhir. Masuk lagi.")
	case errors.Is(err, domain.ErrTwoFactorRequired):
		httpx.Error(w, http.StatusUnauthorized, "invalid_credentials", "Email atau kata sandi salah.")
	case errors.Is(err, domain.ErrSigningPinNotSet):
		httpx.Error(w, http.StatusConflict, "signing_pin_not_set", "PIN penandatanganan belum diatur.")
	default:
		return false
	}
	return true
}
