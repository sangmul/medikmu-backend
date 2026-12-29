// Package privacyhttp exposes the privacy module: the patient's access log, sharing grants and codes, and the staff
// redeem endpoint.
package privacyhttp

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/privacy/domain"
	"github.com/sangmul/medikmu-backend/internal/privacy/service"
)

// Privacy is the subset of the privacy service the HTTP layer needs.
type Privacy interface {
	AccessLog(ctx context.Context, who authctx.Principal, q service.LogQuery) (domain.LogPage, error)
	Grants(ctx context.Context, who authctx.Principal, memberID string) ([]domain.Grant, error)
	SetGrant(ctx context.Context, who authctx.Principal, grantID string, allowed bool) (domain.Grant, error)
	CreateCode(ctx context.Context, who authctx.Principal, memberID, scope string) (service.Code, error)
	Redeem(ctx context.Context, who authctx.Principal, code string) (service.Redemption, error)
}

// Handler serves the privacy endpoints.
type Handler struct {
	svc         Privacy
	verify      httpx.TokenVerifier
	redeemLimit *httpx.Limiter
	createLimit *httpx.Limiter
}

// Option configures a Handler.
type Option func(*Handler)

// WithLimiters rate-limits redeeming (per staff user) and creating codes (per account).
func WithLimiters(redeem, create *httpx.Limiter) Option {
	return func(h *Handler) { h.redeemLimit, h.createLimit = redeem, create }
}

// New returns a Handler.
func New(svc Privacy, verify httpx.TokenVerifier, opts ...Option) *Handler {
	h := &Handler{svc: svc, verify: verify}
	for _, o := range opts {
		o(h)
	}
	return h
}

// Mount registers the routes. Authorization lives in the service.
func (h *Handler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	route := func(pattern string, f http.HandlerFunc) { mux.Handle(pattern, auth(f)) }
	route("GET /api/v1/me/access-log", h.accessLog)
	route("GET /api/v1/me/sharing-grants", h.grants)
	route("PUT /api/v1/me/sharing-grants/{id}", h.setGrant)
	route("POST /api/v1/me/sharing-codes", h.createCode)
	route("POST /api/v1/sharing-codes/redeem", h.redeem)
}

func respond(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, status, v)
}

func limited(w http.ResponseWriter, l *httpx.Limiter, key string) bool {
	if l == nil {
		return false
	}
	ok, retry := l.Allow(key)
	if ok {
		return false
	}
	w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
	httpx.Error(w, http.StatusTooManyRequests, "rate_limited", "Terlalu banyak permintaan. Coba lagi nanti.")
	return true
}

type actorBody struct {
	Name         string  `json:"name"`
	Role         string  `json:"role"`
	FacilityName *string `json:"facility_name"`
}

type logBody struct {
	ID             string    `json:"id"`
	FamilyMemberID string    `json:"family_member_id"`
	At             string    `json:"at"`
	Action         string    `json:"action"`
	Resource       string    `json:"resource"`
	Actor          actorBody `json:"actor"`
	Basis          string    `json:"basis"`
}

func (h *Handler) accessLog(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	in := service.LogQuery{FamilyMemberID: q.Get("family_member_id"), From: q.Get("from"), To: q.Get("to"), Cursor: q.Get("cursor")}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n == 0 {
			httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", map[string]string{"limit": "harus berupa angka antara 1 dan 100"})
			return
		}
		in.Limit = n
	}
	page, err := h.svc.AccessLog(r.Context(), who, in)
	if err != nil {
		writeError(w, err)
		return
	}
	data := make([]logBody, len(page.Entries))
	for i, e := range page.Entries {
		a := actorBody{Name: e.ActorName, Role: e.ActorRole}
		if e.FacilityName != "" {
			f := e.FacilityName
			a.FacilityName = &f
		}
		data[i] = logBody{ID: e.ID, FamilyMemberID: e.FamilyMemberID, At: e.At.UTC().Format(time.RFC3339), Action: e.Action, Resource: e.Resource, Actor: a, Basis: e.Basis}
	}
	var next any
	if c := service.EncodeCursor(page.Next); c != "" {
		next = c
	}
	respond(w, http.StatusOK, map[string]any{"data": data, "next_cursor": next})
}

type granteeBody struct {
	Type string `json:"type"`
	ID   string `json:"id"`
	Name string `json:"name"`
}

type grantBody struct {
	ID        string      `json:"id"`
	Grantee   granteeBody `json:"grantee"`
	Scope     string      `json:"scope"`
	Access    string      `json:"access"`
	Allowed   bool        `json:"allowed"`
	Locked    bool        `json:"locked"`
	UpdatedAt string      `json:"updated_at"`
}

func toGrant(g domain.Grant) grantBody {
	return grantBody{ID: g.ID, Grantee: granteeBody{Type: "facility", ID: g.FacilityID, Name: g.FacilityName}, Scope: g.Scope, Access: g.Access,
		Allowed: g.Allowed, Locked: g.Locked, UpdatedAt: g.UpdatedAt.UTC().Format(time.RFC3339)}
}

func (h *Handler) grants(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	memberID := r.URL.Query().Get("family_member_id")
	if memberID == "" {
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", map[string]string{"family_member_id": "wajib diisi"})
		return
	}
	gs, err := h.svc.Grants(r.Context(), who, memberID)
	if err != nil {
		writeError(w, err)
		return
	}
	data := make([]grantBody, len(gs))
	for i, g := range gs {
		data[i] = toGrant(g)
	}
	respond(w, http.StatusOK, map[string]any{"data": data})
}

func (h *Handler) setGrant(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Allowed *bool `json:"allowed"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil || req.Allowed == nil {
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", map[string]string{"allowed": "wajib diisi (true atau false)"})
		return
	}
	g, err := h.svc.SetGrant(r.Context(), who, r.PathValue("id"), *req.Allowed)
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusOK, toGrant(g))
}

func (h *Handler) createCode(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	if limited(w, h.createLimit, who.UserID) {
		return
	}
	var req struct {
		FamilyMemberID string `json:"family_member_id"`
		Scope          string `json:"scope"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return
	}
	c, err := h.svc.CreateCode(r.Context(), who, req.FamilyMemberID, req.Scope)
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusCreated, map[string]string{"code": c.Code, "scope": c.Scope, "expires_at": c.ExpiresAt.UTC().Format(time.RFC3339)})
}

func (h *Handler) redeem(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	if limited(w, h.redeemLimit, who.UserID) {
		return
	}
	var req struct {
		Code string `json:"code"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return
	}
	res, err := h.svc.Redeem(r.Context(), who, req.Code)
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusOK, map[string]any{
		"patient":    map[string]string{"full_name": res.FullName, "birth_date": res.BirthDate.Format(time.DateOnly), "sex": res.Sex},
		"scope":      res.Scope,
		"access":     res.Access,
		"expires_at": nil,
	})
}

func writeError(w http.ResponseWriter, err error) {
	var ve *domain.ValidationError
	switch {
	case errors.As(err, &ve):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", ve.Fields)
	case errors.Is(err, domain.ErrFamilyMemberNotFound):
		httpx.Error(w, http.StatusNotFound, "family_member_not_found", "Anggota keluarga tidak ditemukan.")
	case errors.Is(err, domain.ErrGrantNotFound):
		httpx.Error(w, http.StatusNotFound, "grant_not_found", "Izin tidak ditemukan.")
	case errors.Is(err, domain.ErrGrantLocked):
		httpx.Error(w, http.StatusConflict, "grant_locked", "Akses fasilitas yang merawat hanya bisa dihentikan dengan memutuskan tautan.")
	case errors.Is(err, domain.ErrCodeInvalid):
		httpx.Error(w, http.StatusNotFound, "code_invalid", "Kode tidak valid, sudah dipakai, atau kedaluwarsa.")
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Anda tidak memiliki akses.")
	default:
		slog.Error("privacy request failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal", "Terjadi kesalahan pada server.")
	}
}
