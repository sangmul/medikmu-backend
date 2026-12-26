// Package medicineshttp serves the patient-facing medicine catalog.
package medicineshttp

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/sangmul/medikmu-backend/internal/medicines/domain"
	"github.com/sangmul/medikmu-backend/internal/medicines/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// Catalog is the subset of the service the HTTP layer needs.
type Catalog interface {
	List(ctx context.Context, who authctx.Principal, in service.Input) (service.Page, error)
	Get(ctx context.Context, who authctx.Principal, id string) (domain.Medicine, error)
}

// Handler serves the endpoints.
type Handler struct {
	svc     Catalog
	verify  httpx.TokenVerifier
	limiter *httpx.Limiter
}

// Option customises a Handler.
type Option func(*Handler)

// WithLimiter limits reads per user.
func WithLimiter(l *httpx.Limiter) Option { return func(h *Handler) { h.limiter = l } }

// New returns a Handler.
func New(svc Catalog, verify httpx.TokenVerifier, opts ...Option) *Handler {
	h := &Handler{svc: svc, verify: verify}
	for _, o := range opts {
		o(h)
	}
	return h
}

// Mount registers the routes.
func (h *Handler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	mux.Handle("GET /api/v1/medicines", auth(http.HandlerFunc(h.list)))
	mux.Handle("GET /api/v1/medicines/{id}", auth(http.HandlerFunc(h.get)))
}

// body is the JSON of a medicine. Fields that need a reviewed clinical source are empty (null or []) until a reviewer approved them (#121).
func body(m domain.Medicine, detail bool) map[string]any {
	b := map[string]any{
		"id": m.ID, "name": m.Name, "brand_examples": []string{}, "form": m.Form, "strength": nilIfEmpty(m.Strength), "class": m.Class,
		"active_ingredient": m.ActiveIngredient, "indications": nil, "how_to_take": nil, "warnings": []string{}, "pregnancy_category": nil,
		"prescription_only": nil, "source": domain.Source,
	}
	if detail {
		b["side_effects"], b["interactions"], b["storage"] = []string{}, []domain.Interaction{}, nil
	}
	if i := m.Info; i != nil { // reviewed text only: the store joins nothing else
		b["brand_examples"], b["indications"], b["how_to_take"] = orEmpty(i.BrandExamples), nilIfEmpty(i.Indications), nilIfEmpty(i.HowToTake)
		b["warnings"], b["pregnancy_category"], b["prescription_only"], b["source"] = orEmpty(i.Warnings), nilIfEmpty(i.PregnancyCategory), i.PrescriptionOnly, i.Source
		if detail {
			b["side_effects"], b["storage"] = orEmpty(i.SideEffects), nilIfEmpty(i.Storage)
			if i.Interactions != nil {
				b["interactions"] = i.Interactions
			}
		}
	}
	return b
}

func orEmpty(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (h *Handler) allow(w http.ResponseWriter, who authctx.Principal) bool {
	if h.limiter == nil {
		return true
	}
	ok, retry := h.limiter.Allow(who.UserID)
	if !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
		httpx.Error(w, http.StatusTooManyRequests, "rate_limited", "Terlalu banyak permintaan. Coba lagi nanti.")
	}
	return ok
}

// cacheable marks reference data cacheable by the app (the response holds nothing personal).
func cacheable(w http.ResponseWriter) { w.Header().Set("Cache-Control", "private, max-age=3600") }

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	if !h.allow(w, who) {
		return
	}
	q := r.URL.Query()
	in := service.Input{Q: q.Get("q"), Form: q.Get("form"), Cursor: q.Get("cursor")}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			writeError(w, &domain.ValidationError{Fields: map[string]string{"limit": "harus berupa angka"}})
			return
		}
		in.Limit = n
	}
	page, err := h.svc.List(r.Context(), who, in)
	if err != nil {
		writeError(w, err)
		return
	}
	items := make([]map[string]any, len(page.Medicines))
	for i, m := range page.Medicines {
		items[i] = body(m, false)
	}
	var next any
	if page.Next != "" {
		next = page.Next
	}
	cacheable(w)
	httpx.JSON(w, http.StatusOK, map[string]any{"data": items, "next_cursor": next})
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	if !h.allow(w, who) {
		return
	}
	m, err := h.svc.Get(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	cacheable(w)
	httpx.JSON(w, http.StatusOK, body(m, true))
}

func writeError(w http.ResponseWriter, err error) {
	var ve *domain.ValidationError
	switch {
	case errors.As(err, &ve):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", ve.Fields)
	case errors.Is(err, domain.ErrNotFound):
		httpx.Error(w, http.StatusNotFound, "medicine_not_found", "Obat tidak ditemukan.")
	case errors.Is(err, service.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Anda tidak memiliki akses.")
	default:
		slog.Error("medicines request failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal", "Terjadi kesalahan pada server.")
	}
}
