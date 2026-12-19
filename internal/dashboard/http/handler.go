// Package dashboardhttp serves GET /dashboard/stats.
package dashboardhttp

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/sangmul/medikmu-backend/internal/dashboard/domain"
	"github.com/sangmul/medikmu-backend/internal/dashboard/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// Dashboard is the subset of the service the HTTP layer needs.
type Dashboard interface {
	Stats(ctx context.Context, a authctx.Principal, q service.Query) (service.Result, error)
}

// Handler serves the endpoint.
type Handler struct {
	svc    Dashboard
	verify httpx.TokenVerifier
}

// New returns a Handler.
func New(svc Dashboard, verify httpx.TokenVerifier) *Handler {
	return &Handler{svc: svc, verify: verify}
}

// Mount registers the route.
func (h *Handler) Mount(mux *http.ServeMux) {
	mux.Handle("GET /api/v1/dashboard/stats", httpx.RequireAuth(h.verify)(http.HandlerFunc(h.stats)))
}

func (h *Handler) stats(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	q := r.URL.Query()
	res, err := h.svc.Stats(r.Context(), a, service.Query{View: q.Get("view"), DoctorID: q.Get("doctor_id"), Date: q.Get("date")})
	var ve *domain.ValidationError
	switch {
	case errors.As(err, &ve):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Permintaan tidak valid.", ve.Fields)
		return
	case errors.Is(err, domain.ErrForbidden), errors.Is(err, domain.ErrFacilityNotSet):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Anda tidak memiliki akses ke dasbor ini.")
		return
	case errors.Is(err, domain.ErrDoctorNotFound):
		httpx.Error(w, http.StatusNotFound, "doctor_not_found", "Dokter tidak ditemukan.")
		return
	case err != nil:
		slog.Error("dashboard stats failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Terjadi kesalahan pada server.")
		return
	}
	hd := w.Header()
	hd.Set("ETag", res.ETag)
	hd.Set("Cache-Control", "private, no-cache")
	if r.Header.Get("If-None-Match") == res.ETag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	hd.Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(res.Body)
}
