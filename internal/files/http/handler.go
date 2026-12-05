// Package fileshttp exposes the files module over HTTP.
package fileshttp

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/sangmul/medikmu-backend/internal/files/domain"
	"github.com/sangmul/medikmu-backend/internal/files/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// Files is the subset of the files service the HTTP layer needs.
type Files interface {
	Declare(ctx context.Context, who authctx.Principal, in service.DeclareInput) (service.Declared, error)
	Complete(ctx context.Context, who authctx.Principal, id string) (domain.File, error)
	Get(ctx context.Context, who authctx.Principal, id, disposition string) (service.Download, error)
	Delete(ctx context.Context, who authctx.Principal, id string) error
}

// Handler serves /files.
type Handler struct {
	svc     Files
	verify  httpx.TokenVerifier
	limiter *httpx.Limiter // declares per user: 60/minute
}

// New returns a Handler.
func New(svc Files, verify httpx.TokenVerifier) *Handler {
	return &Handler{svc: svc, verify: verify, limiter: httpx.NewLimiter(60, 60)}
}

// Mount registers the routes.
func (h *Handler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	mux.Handle("POST /api/v1/files", auth(http.HandlerFunc(h.declare)))
	mux.Handle("POST /api/v1/files/{id}/complete", auth(http.HandlerFunc(h.complete)))
	mux.Handle("GET /api/v1/files/{id}", auth(http.HandlerFunc(h.get)))
	mux.Handle("DELETE /api/v1/files/{id}", auth(http.HandlerFunc(h.delete)))
}

type declareRequest struct {
	Purpose     string `json:"purpose"`
	FileName    string `json:"file_name"`
	ContentType string `json:"content_type"`
	SizeBytes   int64  `json:"size_bytes"`
	SHA256      string `json:"sha256"`
}

type uploadResponse struct {
	Method    string            `json:"method"`
	URL       string            `json:"url"`
	Headers   map[string]string `json:"headers"`
	ExpiresAt string            `json:"expires_at"`
}

type downloadResponse struct {
	URL       string `json:"url"`
	ExpiresAt string `json:"expires_at"`
}

type fileResponse struct {
	ID          string            `json:"id"`
	Purpose     string            `json:"purpose"`
	FileName    string            `json:"file_name"`
	ContentType string            `json:"content_type"`
	SizeBytes   int64             `json:"size_bytes"`
	Status      string            `json:"status"`
	Upload      *uploadResponse   `json:"upload,omitempty"`
	Download    *downloadResponse `json:"download,omitempty"`
	CreatedAt   string            `json:"created_at"`
}

func toFile(f domain.File) fileResponse {
	return fileResponse{ID: f.ID, Purpose: f.Purpose, FileName: f.FileName, ContentType: f.ContentType,
		SizeBytes: f.SizeBytes, Status: f.Status, CreatedAt: f.CreatedAt.UTC().Format(time.RFC3339)}
}

func (h *Handler) declare(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	if ok, wait := h.limiter.Allow(who.UserID); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		httpx.Error(w, http.StatusTooManyRequests, "too_many_requests", "Terlalu banyak permintaan. Coba lagi sebentar lagi.")
		return
	}
	var req declareRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return
	}
	d, err := h.svc.Declare(r.Context(), who, service.DeclareInput{
		Purpose: req.Purpose, FileName: req.FileName, ContentType: req.ContentType, SizeBytes: req.SizeBytes, SHA256: req.SHA256,
	})
	if err != nil {
		writeError(w, r, err)
		return
	}
	out := toFile(d.File)
	out.Upload = &uploadResponse{Method: d.Upload.Method, URL: d.Upload.URL, Headers: d.Upload.Headers,
		ExpiresAt: d.Upload.ExpiresAt.UTC().Format(time.RFC3339)}
	write(w, http.StatusCreated, out)
}

func (h *Handler) complete(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	f, err := h.svc.Complete(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	write(w, http.StatusOK, toFile(f))
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	d, err := h.svc.Get(r.Context(), who, r.PathValue("id"), r.URL.Query().Get("disposition"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	out := toFile(d.File)
	out.Download = &downloadResponse{URL: d.URL, ExpiresAt: d.ExpiresAt.UTC().Format(time.RFC3339)}
	write(w, http.StatusOK, out)
}

func (h *Handler) delete(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	if err := h.svc.Delete(r.Context(), who, r.PathValue("id")); err != nil {
		writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// write sends JSON that carries signed URLs: never cache it.
func write(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, status, v)
}

func writeError(w http.ResponseWriter, r *http.Request, err error) {
	var ve *domain.ValidationError
	switch {
	case errors.As(err, &ve):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", ve.Fields)
	case errors.Is(err, domain.ErrTooLarge):
		httpx.Error(w, http.StatusRequestEntityTooLarge, "file_too_large", "Ukuran berkas melebihi batas.")
	case errors.Is(err, domain.ErrUnsupportedType):
		httpx.Error(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Jenis berkas tidak didukung.")
	case errors.Is(err, domain.ErrNotFound):
		httpx.Error(w, http.StatusNotFound, "file_not_found", "Berkas tidak ditemukan.")
	case errors.Is(err, domain.ErrNotUploaded):
		httpx.Error(w, http.StatusConflict, "file_not_uploaded", "Berkas belum diunggah.")
	case errors.Is(err, domain.ErrMismatch):
		httpx.Error(w, http.StatusUnprocessableEntity, "file_mismatch", "Berkas tidak sesuai dengan yang dideklarasikan dan telah dihapus.")
	case errors.Is(err, domain.ErrNotReady):
		httpx.Error(w, http.StatusConflict, "file_not_ready", "Berkas belum siap.")
	case errors.Is(err, domain.ErrInUse):
		httpx.Error(w, http.StatusConflict, "file_in_use", "Berkas sedang dipakai dan tidak dapat dihapus.")
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Anda tidak memiliki akses.")
	default:
		slog.Error("files request failed", "error", err, "path", r.URL.Path)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Terjadi kesalahan pada server.")
	}
}
