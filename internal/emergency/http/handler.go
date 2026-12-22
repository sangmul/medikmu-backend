// Package emergencyhttp serves the emergency room endpoints (#70).
package emergencyhttp

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/sangmul/medikmu-backend/internal/emergency/domain"
	"github.com/sangmul/medikmu-backend/internal/emergency/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/idempotency"
)

type ctx = context.Context

// Emergency is the subset of the service the HTTP layer needs.
type Emergency interface {
	Register(ctx ctx, a authctx.Principal, in service.RegisterInput) (service.View, error)
	List(ctx ctx, a authctx.Principal, q service.ListQuery) (service.Page, error)
	Queue(ctx ctx, a authctx.Principal) ([]service.RowView, error)
	Beds(ctx ctx, a authctx.Principal) ([]domain.Bed, error)
	Get(ctx ctx, a authctx.Principal, id string) (service.View, error)
	LinkPatient(ctx ctx, a authctx.Principal, id, patientID string) (service.View, error)
	Start(ctx ctx, a authctx.Principal, id string) (service.View, error)
	AddReading(ctx ctx, a authctx.Principal, id string, r domain.Reading) (service.ReadingResult, error)
	AddNote(ctx ctx, a authctx.Principal, id, text string) (domain.Note, error)
	ChangeTriage(ctx ctx, a authctx.Principal, id string, level int, reason string) (service.View, error)
	Observe(ctx ctx, a authctx.Principal, id, bed string, reviewIn int) (service.View, error)
	Review(ctx ctx, a authctx.Principal, id string, in int) (service.View, error)
	Close(ctx ctx, a authctx.Principal, id string, in service.CloseInput) (service.View, error)
	Summary(ctx ctx, a authctx.Principal, date string) (domain.Summary, error)
	ExportRegister(ctx ctx, a authctx.Principal, from, to string) ([]byte, error)
	GiveMedication(ctx ctx, a authctx.Principal, caseID string, in service.GiveInput) (service.GiveResult, error)
	ListMedications(ctx ctx, a authctx.Principal, caseID string, includeVoided bool) ([]domain.Medication, error)
	VoidMedication(ctx ctx, a authctx.Principal, caseID, medID, reason string) (service.VoidResult, error)
	Stock(ctx ctx, a authctx.Principal) ([]domain.StockRow, error)
	Services(ctx ctx, a authctx.Principal, caseID string) (service.ServiceList, error)
	Charge(ctx ctx, a authctx.Principal, caseID string, in service.ChargeInput) (service.ChargeResult, error)
	Bill(ctx ctx, a authctx.Principal, caseID string) (service.BillResult, error)
}

// Handler serves the endpoints.
type Handler struct {
	svc    Emergency
	verify httpx.TokenVerifier
	idem   idempotency.Store
}

// New returns a Handler; idem (optional) stores the Idempotency-Key of POST /emergency/cases.
func New(svc Emergency, verify httpx.TokenVerifier, idem idempotency.Store) *Handler {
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
	mux.Handle("POST /api/v1/emergency/cases", auth(idem(http.HandlerFunc(h.register))))
	mux.Handle("GET /api/v1/emergency/cases", f(h.list))
	mux.Handle("GET /api/v1/emergency/queue", f(h.queue))
	mux.Handle("GET /api/v1/emergency/beds", f(h.beds))
	mux.Handle("GET /api/v1/emergency/summary", f(h.summary))
	mux.Handle("GET /api/v1/emergency/register.csv", f(h.exportCSV))
	mux.Handle("GET /api/v1/emergency/cases/{id}", f(h.get))
	mux.Handle("PUT /api/v1/emergency/cases/{id}/patient", f(h.link))
	mux.Handle("POST /api/v1/emergency/cases/{id}/start-treatment", f(h.start))
	mux.Handle("POST /api/v1/emergency/cases/{id}/readings", f(h.reading))
	mux.Handle("POST /api/v1/emergency/cases/{id}/notes", f(h.note))
	mux.Handle("POST /api/v1/emergency/cases/{id}/triage", f(h.triage))
	mux.Handle("POST /api/v1/emergency/cases/{id}/observation", f(h.observe))
	mux.Handle("PUT /api/v1/emergency/cases/{id}/review", f(h.review))
	mux.Handle("POST /api/v1/emergency/cases/{id}/close", f(h.close))
	h.mountMedication(mux, auth, idem)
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

func bad(w http.ResponseWriter) {
	httpx.Error(w, http.StatusBadRequest, "invalid_json", "Isi permintaan tidak valid.")
}

func readingBody(r domain.Reading) map[string]any {
	return map[string]any{"at": ts(r.At), "by": r.By, "temp": r.Temp, "hr": r.HR, "rr": r.RR, "spo2": r.SpO2, "bp_sys": r.BPSys, "bp_dia": r.BPDia, "gcs": r.GCS, "note": nz(r.Note)}
}

func noteBody(n domain.Note) map[string]any {
	return map[string]any{"at": ts(n.At), "by": n.By, "text": n.Text}
}

func hintBody(h *domain.Hint) any {
	if h == nil {
		return nil
	}
	return map[string]any{"level": h.Level, "why": h.Why}
}

func caseBody(v service.View) map[string]any {
	c := v.Case
	readings := make([]map[string]any, len(c.Readings))
	for i, r := range c.Readings {
		readings[i] = readingBody(r)
	}
	notes := make([]map[string]any, len(c.Notes))
	for i, n := range c.Notes {
		notes[i] = noteBody(n)
	}
	var outcome any
	if c.Outcome != nil {
		outcome = map[string]any{"kind": c.Outcome.Kind, "text": c.Outcome.Text, "destination": nz(c.Outcome.Destination), "transport": nz(c.Outcome.Transport)}
	}
	body := map[string]any{"id": c.ID, "number": c.Number, "patient_id": nz(c.PatientID), "name": c.Name, "age": c.Age, "sex": c.Sex,
		"arrived_at": ts(c.ArrivedAt), "arrival": c.Arrival, "complaint": c.Complaint, "triage": c.Triage, "triage_label": domain.LevelLabel(c.Triage),
		"status": c.Status, "seen_at": tsp(c.SeenAt), "waited_minutes": v.Waited, "over_target": v.OverTarget, "readings": readings, "notes": notes,
		"bed": nz(c.Bed), "obs_started_at": tsp(c.ObsStartedAt), "review_at": tsp(c.ReviewAt), "review_overdue": v.ReviewOverdue,
		"closed_at": tsp(c.ClosedAt), "outcome": outcome, "attended_by": nz(c.AttendedBy)}
	if v.Ahead != nil {
		ahead := make([]map[string]any, len(v.Ahead))
		for i, a := range v.Ahead {
			ahead[i] = map[string]any{"id": a.ID, "number": a.Number, "triage": a.Triage}
		}
		body["urgent_ahead"] = ahead
	}
	return body
}

func rowBody(r service.RowView) map[string]any {
	return map[string]any{"id": r.ID, "number": r.Number, "name": r.Name, "age": r.Age, "triage": r.Triage, "triage_label": domain.LevelLabel(r.Triage),
		"status": r.Status, "arrived_at": ts(r.ArrivedAt), "waited_minutes": r.Waited, "over_target": r.OverTarget, "complaint": nz(r.Complaint)}
}

func rowsBody(rows []service.RowView) []map[string]any {
	out := make([]map[string]any, len(rows))
	for i, r := range rows {
		out[i] = rowBody(r)
	}
	return out
}

func writeError(w http.ResponseWriter, err error) {
	var ve *domain.ValidationError
	var low *domain.TriageTooLowError
	var worry *domain.WorryingError
	switch {
	case errors.As(err, &ve):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", ve.Fields)
	case errors.As(err, &low):
		httpx.ErrorDetails(w, 422, "triage_too_low", "Naikkan level triase, atau ukur ulang jika pengukuran pertama salah.",
			map[string]any{"hint_level": low.Hint.Level, "why": low.Hint.Why})
	case errors.As(err, &worry):
		httpx.ErrorDetails(w, 409, "readings_worrying", "Nilai terakhir masih mengkhawatirkan. Nilai ulang sebelum pulang, atau rujuk.",
			map[string]any{"why": worry.Hint.Why})
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, 403, "forbidden", "Anda tidak memiliki akses.")
	case errors.Is(err, domain.ErrCaseNotFound):
		httpx.Error(w, 404, "case_not_found", "Kasus IGD tidak ditemukan.")
	case errors.Is(err, domain.ErrPatientNotFound):
		httpx.Error(w, 404, "patient_not_found", "Pasien tidak ditemukan.")
	case errors.Is(err, domain.ErrBedNotFound):
		httpx.Error(w, 404, "bed_not_found", "Tempat tidur observasi tidak ditemukan.")
	case errors.Is(err, domain.ErrAlreadyLinked):
		httpx.Error(w, 409, "case_already_linked", "Kasus ini sudah terhubung dengan pasien.")
	case errors.Is(err, domain.ErrBadTransition):
		httpx.Error(w, 409, "invalid_status_transition", "Status tidak dapat diubah dari kondisi saat ini.")
	case errors.Is(err, domain.ErrCaseClosed):
		httpx.Error(w, 409, "case_closed", "Kasus sudah ditutup.")
	case errors.Is(err, domain.ErrSameLevel):
		httpx.Error(w, 409, "same_level", "Level triase sama dengan yang sekarang.")
	case errors.Is(err, domain.ErrBedOccupied):
		httpx.Error(w, 409, "bed_occupied", "Tempat tidur observasi sedang dipakai.")
	case errors.Is(err, domain.ErrNotSeen):
		httpx.Error(w, 409, "not_seen_yet", "Pasien belum diperiksa. Masukkan ke penanganan dulu.")
	case errors.Is(err, domain.ErrNoReadings):
		httpx.Error(w, 422, "no_readings", "Isi minimal satu pengukuran atau catatan.")
	case errors.Is(err, domain.ErrBPIncomplete):
		httpx.Error(w, 422, "blood_pressure_incomplete", "Isi kedua angka tekanan darah atau kosongkan keduanya.")
	case errors.Is(err, domain.ErrNameRequired):
		httpx.Error(w, 422, "name_required", "Isi nama, atau gunakan Unknown male atau Unknown female bila belum diketahui.")
	case errors.Is(err, domain.ErrComplaint):
		httpx.Error(w, 422, "complaint_required", "Keluhan minimal 3 karakter.")
	case errors.Is(err, domain.ErrTextRequired):
		httpx.Error(w, 422, "text_required", "Isi anjuran (pulang) atau alasan dan tindakan (rujuk), minimal 3 karakter.")
	case errors.Is(err, domain.ErrDestination):
		httpx.Error(w, 422, "destination_required", "Isi tujuan rujukan.")
	case errors.Is(err, domain.ErrTransport):
		httpx.Error(w, 422, "transport_required", "Isi cara transportasi.")
	case errors.Is(err, domain.ErrInvalidCursor):
		httpx.ErrorDetails(w, 422, "validation_failed", "Data tidak valid.", map[string]string{"cursor": "tidak valid"})
	case medicationError(w, err):
	default:
		slog.Error("emergency request failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal", "Terjadi kesalahan pada server.")
	}
}

type readingReq struct {
	Temp  *float64 `json:"temp"`
	HR    *int     `json:"hr"`
	RR    *int     `json:"rr"`
	SpO2  *int     `json:"spo2"`
	BPSys *int     `json:"bp_sys"`
	BPDia *int     `json:"bp_dia"`
	GCS   *int     `json:"gcs"`
	Note  *string  `json:"note"`
}

func (q readingReq) reading() domain.Reading {
	r := domain.Reading{Temp: q.Temp, HR: q.HR, RR: q.RR, SpO2: q.SpO2, BPSys: q.BPSys, BPDia: q.BPDia, GCS: q.GCS}
	if q.Note != nil {
		r.Note = *q.Note
	}
	return r
}

func str(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func (h *Handler) register(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		PatientID *string     `json:"patient_id"`
		Name      *string     `json:"name"`
		Age       *string     `json:"age"`
		Sex       *string     `json:"sex"`
		Arrival   string      `json:"arrival"`
		Complaint string      `json:"complaint"`
		Triage    int         `json:"triage"`
		Reading   *readingReq `json:"reading"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		bad(w)
		return
	}
	in := service.RegisterInput{PatientID: str(req.PatientID), Name: str(req.Name), Age: str(req.Age), Sex: str(req.Sex), Arrival: req.Arrival, Complaint: req.Complaint, Triage: req.Triage}
	if req.Reading != nil {
		rd := req.Reading.reading()
		in.Reading = &rd
	}
	v, err := h.svc.Register(r.Context(), who, in)
	if err != nil {
		writeError(w, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusCreated, caseBody(v))
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	p, err := h.svc.List(r.Context(), who, service.ListQuery{Status: q.Get("status"), Date: q.Get("date"), Q: q.Get("q"), Triage: q.Get("triage"), Limit: limit, Cursor: q.Get("cursor")})
	if err != nil {
		writeError(w, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{"data": rowsBody(p.Rows), "next_cursor": nz(p.Next)})
}

func (h *Handler) queue(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	rows, err := h.svc.Queue(r.Context(), who)
	if err != nil {
		writeError(w, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{"data": rowsBody(rows)})
}

func (h *Handler) beds(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	beds, err := h.svc.Beds(r.Context(), who)
	if err != nil {
		writeError(w, err)
		return
	}
	out := make([]map[string]any, len(beds))
	for i, b := range beds {
		out[i] = map[string]any{"name": b.Name, "case_id": nz(b.CaseID)}
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{"data": out})
}

func (h *Handler) caseResult(w http.ResponseWriter, v service.View, err error) {
	if err != nil {
		writeError(w, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, caseBody(v))
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	v, err := h.svc.Get(r.Context(), who, r.PathValue("id"))
	h.caseResult(w, v, err)
}

func (h *Handler) link(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		PatientID string `json:"patient_id"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		bad(w)
		return
	}
	v, err := h.svc.LinkPatient(r.Context(), who, r.PathValue("id"), req.PatientID)
	h.caseResult(w, v, err)
}

func (h *Handler) start(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	v, err := h.svc.Start(r.Context(), who, r.PathValue("id"))
	h.caseResult(w, v, err)
}

func (h *Handler) reading(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req readingReq
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		bad(w)
		return
	}
	res, err := h.svc.AddReading(r.Context(), who, r.PathValue("id"), req.reading())
	if err != nil {
		writeError(w, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusCreated, map[string]any{"reading": readingBody(res.Reading), "triage_hint": hintBody(res.Hint)})
}

func (h *Handler) note(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Text string `json:"text"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		bad(w)
		return
	}
	n, err := h.svc.AddNote(r.Context(), who, r.PathValue("id"), req.Text)
	if err != nil {
		writeError(w, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusCreated, noteBody(n))
}

func (h *Handler) triage(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Level  int    `json:"level"`
		Reason string `json:"reason"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		bad(w)
		return
	}
	v, err := h.svc.ChangeTriage(r.Context(), who, r.PathValue("id"), req.Level, req.Reason)
	h.caseResult(w, v, err)
}

func (h *Handler) observe(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Bed             string `json:"bed"`
		ReviewInMinutes int    `json:"review_in_minutes"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		bad(w)
		return
	}
	v, err := h.svc.Observe(r.Context(), who, r.PathValue("id"), req.Bed, req.ReviewInMinutes)
	h.caseResult(w, v, err)
}

func (h *Handler) review(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		InMinutes int `json:"in_minutes"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		bad(w)
		return
	}
	v, err := h.svc.Review(r.Context(), who, r.PathValue("id"), req.InMinutes)
	h.caseResult(w, v, err)
}

func (h *Handler) close(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Kind        string  `json:"kind"`
		Text        string  `json:"text"`
		Destination *string `json:"destination"`
		Transport   *string `json:"transport"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		bad(w)
		return
	}
	v, err := h.svc.Close(r.Context(), who, r.PathValue("id"), service.CloseInput{Kind: req.Kind, Text: req.Text, Destination: str(req.Destination), Transport: str(req.Transport)})
	h.caseResult(w, v, err)
}

func (h *Handler) summary(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	s, err := h.svc.Summary(r.Context(), who, r.URL.Query().Get("date"))
	if err != nil {
		writeError(w, err)
		return
	}
	levels := map[string]int{}
	for l, n := range s.ByLevel {
		levels[strconv.Itoa(l)] = n
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{"arrived": s.Arrived, "waiting": s.Waiting, "in_treatment": s.InTreatment, "observing": s.Observing,
		"closed": s.Closed, "referred": s.Referred, "avg_wait_minutes": s.AvgWaitMinutes, "by_level": levels})
}

func (h *Handler) exportCSV(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	b, err := h.svc.ExportRegister(r.Context(), who, q.Get("from"), q.Get("to"))
	if err != nil {
		writeError(w, err)
		return
	}
	noStore(w)
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="er-register.csv"`)
	_, _ = w.Write(b) //nolint:gosec // a CSV attachment built by the service with formula-safe cells
}
