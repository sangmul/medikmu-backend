// Package printinghttp serves the printable PDFs (#25). Every response is application/pdf, never cached, and needs a
// signed-in caller; there is no public link.
package printinghttp

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/pdf"
	"github.com/sangmul/medikmu-backend/internal/printing/domain"
)

// Printing is what the handler needs of the service.
type Printing interface {
	Prescription(ctx context.Context, who authctx.Principal, id string, strict bool) (pdf.File, error)
	PharmacyPrescription(ctx context.Context, who authctx.Principal, id string, strict bool) (pdf.File, error)
	LabResult(ctx context.Context, who authctx.Principal, id string) (pdf.File, error)
	Requisition(ctx context.Context, who authctx.Principal, id string) (pdf.File, error)
	Summary(ctx context.Context, who authctx.Principal, patientID string) (pdf.File, error)
	Ecg(ctx context.Context, who authctx.Principal, id string) (pdf.File, error)
}

// Handler serves the five documents.
type Handler struct {
	svc    Printing
	verify httpx.TokenVerifier
}

// New builds the handler.
func New(svc Printing, verify httpx.TokenVerifier) *Handler {
	return &Handler{svc: svc, verify: verify}
}

// Mount registers the routes.
func (h *Handler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	mux.Handle("GET /api/v1/prescriptions/{id}/pdf", auth(h.rx(false)))
	mux.Handle("GET /api/v1/pharmacy/prescriptions/{id}/pdf", auth(h.rx(true)))
	mux.Handle("GET /api/v1/lab-results/{id}/pdf", auth(h.doc(func(c context.Context, w authctx.Principal, id string, _ bool) (pdf.File, error) {
		return h.svc.LabResult(c, w, id)
	})))
	mux.Handle("GET /api/v1/lab-orders/{id}/requisition.pdf", auth(h.doc(func(c context.Context, w authctx.Principal, id string, _ bool) (pdf.File, error) {
		return h.svc.Requisition(c, w, id)
	})))
	mux.Handle("GET /api/v1/patients/{id}/summary.pdf", auth(h.doc(func(c context.Context, w authctx.Principal, id string, _ bool) (pdf.File, error) {
		return h.svc.Summary(c, w, id)
	})))
	mux.Handle("GET /api/v1/ecg/{id}/pdf", auth(h.doc(func(c context.Context, w authctx.Principal, id string, _ bool) (pdf.File, error) {
		return h.svc.Ecg(c, w, id)
	})))
}

func (h *Handler) rx(pharmacy bool) http.Handler {
	return h.doc(func(c context.Context, who authctx.Principal, id string, strict bool) (pdf.File, error) {
		if pharmacy {
			return h.svc.PharmacyPrescription(c, who, id, strict)
		}
		return h.svc.Prescription(c, who, id, strict)
	})
}

func (h *Handler) doc(render func(context.Context, authctx.Principal, string, bool) (pdf.File, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		who, _ := authctx.From(r.Context())
		f, err := render(r.Context(), who, r.PathValue("id"), r.URL.Query().Get("strict") == "1")
		if err != nil {
			writeError(w, err)
			return
		}
		pdf.Serve(w, f, r.URL.Query().Get("download") == "1")
	})
}

func writeError(w http.ResponseWriter, err error) {
	w.Header().Set("Cache-Control", "no-store")
	switch {
	case errors.Is(err, domain.ErrNotFound):
		httpx.Error(w, http.StatusNotFound, "not_found", "Data tidak ditemukan.")
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Anda tidak memiliki akses.")
	case errors.Is(err, domain.ErrRxVoid):
		httpx.Error(w, http.StatusConflict, "rx_void", "Resep ini sudah dibatalkan.")
	case errors.Is(err, domain.ErrResultPending):
		httpx.Error(w, http.StatusConflict, "result_pending", "Hasil belum tersedia.")
	case errors.Is(err, domain.ErrNoValues):
		httpx.Error(w, http.StatusConflict, "no_values", "Hasil ini tidak memiliki nilai. Gunakan berkas yang diunggah.")
	case errors.Is(err, domain.ErrNotExternal):
		httpx.Error(w, http.StatusConflict, "not_external", "Pemeriksaan internal tidak memiliki surat pengantar.")
	default:
		slog.Error("print pdf failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal", "Terjadi kesalahan pada server.")
	}
}
