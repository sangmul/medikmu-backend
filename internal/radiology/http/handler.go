// Package radiologyhttp serves the radiology endpoints (#68).
package radiologyhttp

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/idempotency"
	"github.com/sangmul/medikmu-backend/internal/radiology/domain"
	"github.com/sangmul/medikmu-backend/internal/radiology/service"
)

type ctx = context.Context

// Radiology is the subset of the service the HTTP layer needs.
type Radiology interface {
	ExamTypes(ctx ctx, a authctx.Principal) ([]domain.Exam, error)
	Create(ctx ctx, a authctx.Principal, in service.OrderInput) (domain.Order, error)
	List(ctx ctx, a authctx.Principal, f domain.Filter) (service.ListResult, error)
	Take(ctx ctx, a authctx.Principal, id string) (domain.Order, error)
	Resend(ctx ctx, a authctx.Principal, id string) (domain.Order, error)
	Report(ctx ctx, a authctx.Principal, id string, in service.ReportInput) (domain.Order, error)
}

// Handler serves the endpoints.
type Handler struct {
	svc    Radiology
	verify httpx.TokenVerifier
	idem   idempotency.Store
}

// New returns a Handler; idem (optional) stores the Idempotency-Key of POST /radiology/orders.
func New(svc Radiology, verify httpx.TokenVerifier, idem idempotency.Store) *Handler {
	return &Handler{svc: svc, verify: verify, idem: idem}
}

// Mount registers the routes.
func (h *Handler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	idem := func(next http.Handler) http.Handler { return next }
	if h.idem != nil {
		idem = idempotency.Middleware(h.idem)
	}
	f := func(fn http.HandlerFunc) http.Handler { return auth(fn) }
	mux.Handle("GET /api/v1/radiology/exam-types", f(h.examTypes))
	mux.Handle("POST /api/v1/radiology/orders", auth(idem(http.HandlerFunc(h.create))))
	mux.Handle("GET /api/v1/radiology/orders", f(h.list))
	mux.Handle("POST /api/v1/radiology/orders/{id}/take", f(h.take))
	mux.Handle("POST /api/v1/radiology/orders/{id}/resend", f(h.resend))
	mux.Handle("POST /api/v1/radiology/orders/{id}/report", f(h.report))
}

func noStore(w http.ResponseWriter) { w.Header().Set("Cache-Control", "no-store") }
func ts(t time.Time) string         { return t.UTC().Format(time.RFC3339) }

func tsp(t *time.Time) any {
	if t == nil {
		return nil
	}
	return ts(*t)
}

func nz(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func orderBody(o domain.Order) map[string]any {
	var report any
	if o.Report != nil {
		report = map[string]any{"text": o.Report.Text, "by": o.Report.By, "at": ts(o.Report.At), "critical": o.Report.Critical, "phoned_to": nz(o.Report.PhonedTo)}
	}
	return map[string]any{
		"id": o.ID, "admission_id": nz(o.AdmissionID), "patient_id": nz(o.PatientID), "patient_name": o.PatientName, "bed": nz(o.Bed),
		"exam": o.Exam, "exam_code": o.ExamCode, "modality": o.Modality, "reason": o.Reason,
		"ordered_by": map[string]any{"user_id": o.OrderedByID, "full_name": o.OrderedBy}, "ordered_at": ts(o.OrderedAt), "scheduled_at": tsp(o.ScheduledAt),
		"status": o.Status, "pregnant": o.Pregnant, "pregnancy_override": nz(o.PregnancyOverride), "taken_at": tsp(o.TakenAt), "sent_at": tsp(o.SentAt), "report": report,
	}
}

func writeError(w http.ResponseWriter, err error) {
	var ve *domain.ValidationError
	switch {
	case errors.As(err, &ve):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", ve.Fields)
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, 403, "forbidden", "Anda tidak memiliki akses.")
	case errors.Is(err, domain.ErrExamNotFound):
		httpx.Error(w, 422, "exam_not_found", "Jenis pemeriksaan tidak dikenal.")
	case errors.Is(err, domain.ErrPatientRequired):
		httpx.Error(w, 422, "patient_required", "Pilih rawat inap atau pasien, atau isi nama pasien.")
	case errors.Is(err, domain.ErrPregnancyOverride):
		httpx.Error(w, 422, "pregnancy_override_required", "Pasien hamil: tulis alasan melakukan rontgen.")
	case errors.Is(err, domain.ErrReportTooShort):
		httpx.Error(w, 422, "report_too_short", "Hasil bacaan minimal 10 karakter.")
	case errors.Is(err, domain.ErrCriticalPhone):
		httpx.Error(w, 422, "critical_phone_required", "Temuan kritis: tulis siapa di bangsal yang sudah dihubungi.")
	case errors.Is(err, domain.ErrInvalidCursor):
		httpx.ErrorDetails(w, 422, "validation_failed", "Data tidak valid.", map[string]string{"cursor": "tidak valid"})
	case errors.Is(err, domain.ErrOrderNotFound):
		httpx.Error(w, 404, "order_not_found", "Permintaan pemeriksaan tidak ditemukan.")
	case errors.Is(err, domain.ErrAdmissionNotFound):
		httpx.Error(w, 404, "admission_not_found", "Rawat inap tidak ditemukan.")
	case errors.Is(err, domain.ErrPatientNotFound):
		httpx.Error(w, 404, "patient_not_found", "Pasien tidak ditemukan.")
	case errors.Is(err, domain.ErrDuplicateExam):
		httpx.Error(w, 409, "duplicate_exam", "Pemeriksaan yang sama sudah diminta hari ini dan belum dibaca.")
	case errors.Is(err, domain.ErrNotAdmitted):
		httpx.Error(w, 409, "not_admitted", "Pasien tidak sedang dirawat.")
	case errors.Is(err, domain.ErrAlreadyTaken):
		httpx.Error(w, 409, "already_taken", "Gambar sudah diambil.")
	case errors.Is(err, domain.ErrBillClosed):
		httpx.Error(w, 409, "bill_closed", "Tagihan rawat inap sudah dibayar. Pemeriksaan belum ditandai selesai.")
	case errors.Is(err, domain.ErrBadTransition):
		httpx.Error(w, 409, "invalid_status_transition", "Status tidak dapat diubah dari kondisi saat ini.")
	case errors.Is(err, domain.ErrAlreadyReported):
		httpx.Error(w, 409, "already_reported", "Pemeriksaan sudah dibaca.")
	case errors.Is(err, domain.ErrImageNotTaken):
		httpx.Error(w, 409, "image_not_taken", "Ambil gambar terlebih dahulu.")
	default:
		slog.Error("radiology request failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal", "Terjadi kesalahan pada server.")
	}
}

func (h *Handler) examTypes(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	exams, err := h.svc.ExamTypes(r.Context(), who)
	if err != nil {
		writeError(w, err)
		return
	}
	data := make([]map[string]any, len(exams))
	for i, e := range exams {
		data[i] = map[string]any{"code": e.Code, "label": e.Label, "modality": e.Modality, "price": e.Price}
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"data": data})
}

func (h *Handler) create(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		AdmissionID       *string    `json:"admission_id"`
		PatientID         *string    `json:"patient_id"`
		PatientName       *string    `json:"patient_name"`
		ExamCode          string     `json:"exam_code"`
		Reason            string     `json:"reason"`
		ScheduledAt       *time.Time `json:"scheduled_at"`
		Pregnant          bool       `json:"pregnant"`
		PregnancyOverride *string    `json:"pregnancy_override"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_json", "Permintaan tidak valid.")
		return
	}
	in := service.OrderInput{ExamCode: req.ExamCode, Reason: req.Reason, ScheduledAt: req.ScheduledAt, Pregnant: req.Pregnant}
	if req.AdmissionID != nil {
		in.AdmissionID = *req.AdmissionID
	}
	if req.PatientID != nil {
		in.PatientID = *req.PatientID
	}
	if req.PatientName != nil {
		in.PatientName = *req.PatientName
	}
	if req.PregnancyOverride != nil {
		in.PregnancyOverride = *req.PregnancyOverride
	}
	o, err := h.svc.Create(r.Context(), who, in)
	if err != nil {
		writeError(w, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusCreated, orderBody(o))
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	f := domain.Filter{Status: q.Get("status"), AdmissionID: q.Get("admission_id"), Modality: q.Get("modality"), Q: q.Get("q"), Date: q.Get("date"), Cursor: q.Get("cursor")}
	fields := map[string]string{}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			fields["limit"] = "harus berupa angka"
		}
		f.Limit = n
	}
	if f.Date != "" {
		if _, err := time.Parse("2006-01-02", f.Date); err != nil {
			fields["date"] = "format YYYY-MM-DD"
		}
	}
	switch f.Status {
	case "", domain.StatusOrdered, domain.StatusScheduled, domain.StatusWaiting, domain.StatusReported:
	default:
		fields["status"] = "tidak dikenal"
	}
	switch f.Modality {
	case "", domain.Xray, domain.Ultrasound:
	default:
		fields["modality"] = "tidak dikenal"
	}
	if len(fields) > 0 {
		writeError(w, &domain.ValidationError{Fields: fields})
		return
	}
	res, err := h.svc.List(r.Context(), who, f)
	if err != nil {
		writeError(w, err)
		return
	}
	data := make([]map[string]any, len(res.Data))
	for i, o := range res.Data {
		data[i] = orderBody(o)
	}
	var next, longest any
	if res.Next != "" {
		next = res.Next
	}
	if l := res.Summary.LongestWaiting; l != nil {
		longest = map[string]any{"id": l.ID, "minutes": l.Minutes}
	}
	s := res.Summary
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{"data": data, "next_cursor": next, "summary": map[string]any{
		"today": s.Today, "done": s.Done, "scheduled": s.Scheduled, "waiting": s.Waiting, "reported_today": s.ReportedToday,
		"critical_today": s.CriticalToday, "avg_report_minutes": s.AvgReportMinutes, "longest_waiting": longest}})
}

func (h *Handler) result(w http.ResponseWriter, o domain.Order, err error) {
	if err != nil {
		writeError(w, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, orderBody(o))
}

func (h *Handler) take(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	o, err := h.svc.Take(r.Context(), who, r.PathValue("id"))
	h.result(w, o, err)
}

func (h *Handler) resend(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	o, err := h.svc.Resend(r.Context(), who, r.PathValue("id"))
	h.result(w, o, err)
}

func (h *Handler) report(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Text     string  `json:"text"`
		Critical bool    `json:"critical"`
		PhonedTo *string `json:"phoned_to"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_json", "Permintaan tidak valid.")
		return
	}
	in := service.ReportInput{Text: req.Text, Critical: req.Critical}
	if req.PhonedTo != nil {
		in.PhonedTo = *req.PhonedTo
	}
	o, err := h.svc.Report(r.Context(), who, r.PathValue("id"), in)
	h.result(w, o, err)
}
