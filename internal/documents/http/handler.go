// Package documentshttp serves the documents endpoints of the web app.
package documentshttp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/sangmul/medikmu-backend/internal/documents/domain"
	"github.com/sangmul/medikmu-backend/internal/documents/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/pdf"
)

// Documents is the subset of the service the HTTP layer needs.
type Documents interface {
	Create(ctx context.Context, a authctx.Principal, in service.CreateInput) (domain.Document, error)
	Get(ctx context.Context, a authctx.Principal, id string) (domain.Document, error)
	List(ctx context.Context, a authctx.Principal, in service.ListInput) (service.Page, error)
	Update(ctx context.Context, a authctx.Principal, id string, content json.RawMessage) (domain.Document, error)
	Delete(ctx context.Context, a authctx.Principal, id string) error
	Issue(ctx context.Context, a authctx.Principal, id string, in service.IssueInput) (domain.Document, error)
	Void(ctx context.Context, a authctx.Principal, id, reason string) (domain.Document, error)
	Correct(ctx context.Context, a authctx.Principal, id string) (domain.Document, error)
	PDF(ctx context.Context, a authctx.Principal, id string) (pdf.File, error)
	Verify(ctx context.Context, code, number string) (service.PublicDocument, error)
}

// Handler serves the endpoints.
type Handler struct {
	svc    Documents
	verify httpx.TokenVerifier
	rate   *httpx.Limiter // every verify request, per IP
	misses *httpx.Limiter // verify requests that found nothing, per IP: the guard against guessing codes
}

// Option customises a Handler.
type Option func(*Handler)

// New returns a Handler.
func New(svc Documents, verify httpx.TokenVerifier, opts ...Option) *Handler {
	h := &Handler{svc: svc, verify: verify, rate: httpx.NewLimiter(20, 20), misses: httpx.NewHourlyLimiter(30)}
	for _, o := range opts {
		o(h)
	}
	return h
}

// Mount registers the routes.
func (h *Handler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	mux.Handle("POST /api/v1/documents", auth(http.HandlerFunc(h.create)))
	mux.Handle("GET /api/v1/documents", auth(http.HandlerFunc(h.list)))
	mux.Handle("GET /api/v1/documents/{id}", auth(http.HandlerFunc(h.get)))
	mux.Handle("PUT /api/v1/documents/{id}", auth(http.HandlerFunc(h.update)))
	mux.Handle("DELETE /api/v1/documents/{id}", auth(http.HandlerFunc(h.delete)))
	mux.Handle("POST /api/v1/documents/{id}/issue", auth(http.HandlerFunc(h.issue)))
	mux.Handle("POST /api/v1/documents/{id}/void", auth(http.HandlerFunc(h.void)))
	mux.Handle("POST /api/v1/documents/{id}/correct", auth(http.HandlerFunc(h.correct)))
	// GET /documents/{first}/{second} serves both /documents/{id}/pdf and the public /documents/verify/{code}: as two patterns they
	// would overlap on /documents/verify/pdf, which ServeMux refuses.
	mux.HandleFunc("GET /api/v1/documents/{first}/{second}", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.PathValue("first") == "verify":
			h.verifyPublic(w, r)
		case r.PathValue("second") == "pdf":
			auth(http.HandlerFunc(h.pdf)).ServeHTTP(w, r)
		default:
			httpx.Error(w, http.StatusNotFound, "not_found", "Tidak ditemukan.")
		}
	})
}

func respond(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, status, v)
}

func ts(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func tsp(t *time.Time) any {
	if t == nil {
		return nil
	}
	return ts(*t)
}

func nilIf(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func person(p domain.Person) any {
	if p.ID == "" {
		return nil
	}
	return map[string]any{"user_id": p.ID, "name": p.Name}
}

func patientBody(s domain.Snapshot) map[string]any {
	return map[string]any{"name": s.Name, "mrn": s.MRN, "dob": s.DOB, "age": s.Age, "sex": s.Sex, "guardian": s.Guardian}
}

func docBody(d domain.Document) map[string]any {
	var content any = map[string]any{}
	_ = json.Unmarshal(d.Content, &content)
	m := map[string]any{
		"id": d.ID, "type": d.Type, "status": d.Status, "number": nilIf(d.Number), "verification_code": nilIf(d.Code), "patient_id": d.PatientID,
		"patient": patientBody(d.Patient), "visit_id": nilIf(d.VisitID), "content": content, "created_by": person(d.CreatedBy), "created_at": ts(d.CreatedAt),
		"issued_by": nil, "issued_at": tsp(d.IssuedAt), "signed_by": nilIf(d.SignedBy), "signer_credentials": nil,
		"voided_by": nil, "voided_at": tsp(d.VoidedAt), "void_reason": nilIf(d.VoidReason), "supersedes": nilIf(d.Supersedes), "billing": nil, "appointment_id": nilIf(d.Appointment),
	}
	if d.IssuedAt != nil {
		m["issued_by"] = person(domain.Person{ID: d.IssuedBy.ID, Name: d.SignedBy})
	}
	if d.VoidedBy.ID != "" {
		m["voided_by"] = person(d.VoidedBy)
	}
	if d.Credentials != nil {
		m["signer_credentials"] = map[string]any{"str_number": nilIf(d.Credentials.STRNumber), "sip_number": nilIf(d.Credentials.SIPNumber)}
	}
	if b := d.Billing; b != nil {
		m["billing"] = map[string]any{"status": b.Status, "reason": nilIf(b.Reason), "bill_id": nilIf(b.BillID), "line_id": nilIf(b.LineID), "amount": b.Amount}
	}
	return m
}

func (h *Handler) create(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		Type      string          `json:"type"`
		PatientID string          `json:"patient_id"`
		VisitID   string          `json:"visit_id"`
		Content   json.RawMessage `json:"content"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		writeError(w, r, &domain.ValidationError{Fields: map[string]string{"body": "invalid request"}})
		return
	}
	d, err := h.svc.Create(r.Context(), a, service.CreateInput{Type: in.Type, PatientID: in.PatientID, VisitID: in.VisitID, Content: in.Content})
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusCreated, docBody(d))
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	q := r.URL.Query()
	in := service.ListInput{Status: q.Get("status"), Type: q.Get("type"), PatientID: q.Get("patient_id"), VisitID: q.Get("visit_id"), Query: q.Get("q"), From: q.Get("from"), To: q.Get("to"), Cursor: q.Get("cursor")}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			writeError(w, r, &domain.ValidationError{Fields: map[string]string{"limit": "must be a number"}})
			return
		}
		in.Limit = n
	}
	page, err := h.svc.List(r.Context(), a, in)
	if err != nil {
		writeError(w, r, err)
		return
	}
	items := make([]map[string]any, len(page.Documents))
	for i, d := range page.Documents {
		issued := tsp(d.IssuedAt)
		items[i] = map[string]any{"id": d.ID, "type": d.Type, "status": d.Status, "number": nilIf(d.Number), "patient_id": d.PatientID,
			"patient": map[string]any{"name": d.Patient.Name, "mrn": d.Patient.MRN}, "signed_by": nilIf(d.SignedBy), "issued_at": issued, "created_at": ts(d.CreatedAt)}
	}
	var next any
	if page.Next != "" {
		next = page.Next
	}
	respond(w, http.StatusOK, map[string]any{"data": items, "next_cursor": next, "counts": map[string]any{"draft": page.Counts.Draft, "issued": page.Counts.Issued, "void": page.Counts.Void}})
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	d, err := h.svc.Get(r.Context(), a, r.PathValue("id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusOK, docBody(d))
}

func (h *Handler) update(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		Content json.RawMessage `json:"content"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		writeError(w, r, &domain.ValidationError{Fields: map[string]string{"body": "invalid request"}})
		return
	}
	d, err := h.svc.Update(r.Context(), a, r.PathValue("id"), in.Content)
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusOK, docBody(d))
}

func (h *Handler) delete(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	if err := h.svc.Delete(r.Context(), a, r.PathValue("id")); err != nil {
		writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) issue(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		PIN   string `json:"signing_pin"`
		Token string `json:"signing_token"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		writeError(w, r, &domain.ValidationError{Fields: map[string]string{"body": "invalid request"}})
		return
	}
	d, err := h.svc.Issue(r.Context(), a, r.PathValue("id"), service.IssueInput{PIN: in.PIN, Token: in.Token})
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusOK, docBody(d))
}

func (h *Handler) void(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		Reason string `json:"reason"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		writeError(w, r, &domain.ValidationError{Fields: map[string]string{"reason": "required"}})
		return
	}
	d, err := h.svc.Void(r.Context(), a, r.PathValue("id"), in.Reason)
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusOK, docBody(d))
}

func (h *Handler) correct(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	d, err := h.svc.Correct(r.Context(), a, r.PathValue("id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusCreated, docBody(d))
}

func writeError(w http.ResponseWriter, r *http.Request, err error) {
	var ve *domain.ValidationError
	var locked *domain.SigningLockedError
	switch {
	case errors.As(err, &ve):
		code := "validation_failed"
		if ve.Code != "" {
			code = ve.Code
		}
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, code, "Data tidak valid.", ve.Fields)
	case errors.As(err, &locked):
		w.Header().Set("Retry-After", strconv.Itoa(int(locked.RetryAfter.Seconds())+1))
		httpx.Error(w, http.StatusLocked, "signing_locked", "Penandatanganan dikunci sementara karena terlalu banyak PIN yang salah.")
	case errors.Is(err, domain.ErrNotFound):
		httpx.Error(w, http.StatusNotFound, "document_not_found", "Dokumen tidak ditemukan.")
	case errors.Is(err, domain.ErrPatientNotFound):
		httpx.Error(w, http.StatusNotFound, "patient_not_found", "Pasien tidak ditemukan.")
	case errors.Is(err, domain.ErrVisitNotFound):
		httpx.Error(w, http.StatusNotFound, "visit_not_found", "Kunjungan tidak ditemukan.")
	case errors.Is(err, domain.ErrLocked):
		httpx.Error(w, http.StatusConflict, "document_locked", "Surat yang sudah diterbitkan dikunci. Untuk mengubah, terbitkan salinan koreksi atau batalkan.")
	case errors.Is(err, domain.ErrNotDraft):
		httpx.Error(w, http.StatusConflict, "not_a_draft", "Hanya draf yang dapat diterbitkan.")
	case errors.Is(err, domain.ErrNotIssued), errors.Is(err, domain.ErrSupersededClosed):
		httpx.Error(w, http.StatusConflict, "not_issued", "Hanya dokumen yang sudah diterbitkan yang dapat dibatalkan atau dikoreksi.")
	case errors.Is(err, domain.ErrInvalidPin):
		httpx.Error(w, http.StatusForbidden, "invalid_pin", "PIN salah.")
	case errors.Is(err, domain.ErrPinNotSet):
		httpx.Error(w, http.StatusConflict, "signing_pin_not_set", "PIN penandatanganan belum diatur.")
	case errors.Is(err, domain.ErrSigningDown):
		httpx.Error(w, http.StatusServiceUnavailable, "signing_unavailable", "Penandatanganan belum tersedia.")
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Anda tidak memiliki akses.")
	default:
		slog.Error("documents request failed", "error", err, "path", r.URL.Path)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Terjadi kesalahan pada server.")
	}
}

func (h *Handler) pdf(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	f, err := h.svc.PDF(r.Context(), a, r.PathValue("first"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	pdf.Serve(w, f, r.URL.Query().Get("download") == "true")
}

// notFound is the one answer for every miss of the public check.
func notFound(w http.ResponseWriter) {
	httpx.Error(w, http.StatusNotFound, "document_not_found", "Dokumen tidak ditemukan. Anggap surat ini belum terverifikasi.")
}

func (h *Handler) verifyPublic(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	ip := httpx.ClientIP(r, false)
	if ok, retry := h.rate.Allow(ip); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
		httpx.Error(w, http.StatusTooManyRequests, "too_many_requests", "Terlalu banyak percobaan. Coba lagi nanti.")
		return
	}
	code := r.PathValue("second")
	res, err := h.svc.Verify(r.Context(), code, r.URL.Query().Get("number"))
	var ve *domain.ValidationError
	switch {
	case errors.As(err, &ve):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Kode harus 8 karakter.", ve.Fields)
		return
	case errors.Is(err, domain.ErrNotFound):
		// Only a hash prefix of the code is logged, for abuse analysis.
		sum := sha256.Sum256([]byte(code))
		slog.Info("document verification miss", "code_hash", hex.EncodeToString(sum[:4]))
		if ok, retry := h.misses.Allow(ip); !ok {
			w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
			httpx.Error(w, http.StatusTooManyRequests, "too_many_requests", "Terlalu banyak percobaan. Coba lagi nanti.")
			return
		}
		notFound(w)
		return
	case err != nil:
		slog.Error("document verification failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Terjadi kesalahan pada server.")
		return
	}
	v := res.Verification
	doc := map[string]any{"type": v.Type, "type_label": res.TypeLabel, "number": v.Number, "issued_on": v.IssuedOn, "signed_by": v.SignedBy, "facility_name": v.FacilityName, "patient_masked": res.PatientMask}
	if v.VoidedOn != "" {
		doc["voided_on"] = v.VoidedOn
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"valid": res.Valid, "status": v.Status, "document": doc})
}
