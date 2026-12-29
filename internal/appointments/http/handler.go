// Package appointmentshttp exposes the staff side of the appointments module over HTTP.
package appointmentshttp

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/appointments/domain"
	"github.com/sangmul/medikmu-backend/internal/appointments/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/idempotency"
)

// Appointments is the subset of the appointments service the HTTP layer needs.
type Appointments interface {
	Create(ctx context.Context, who authctx.Principal, in service.CreateInput) (service.Result, error)
	Get(ctx context.Context, who authctx.Principal, id string) (service.Detail, error)
	List(ctx context.Context, who authctx.Principal, q service.ListQuery) (service.Page, error)
	Counts(ctx context.Context, who authctx.Principal, from, to, doctorID string) ([]domain.DayCount, error)
	Update(ctx context.Context, who authctx.Principal, id string, in service.UpdateInput) (service.Result, error)
	Cancel(ctx context.Context, who authctx.Principal, id, reason string) error
}

// Handler serves the appointments endpoints.
type Handler struct {
	svc    Appointments
	verify httpx.TokenVerifier
	idem   idempotency.Store
}

// Option customises a Handler.
type Option func(*Handler)

// WithIdempotency enables the Idempotency-Key header on POST /appointments.
func WithIdempotency(s idempotency.Store) Option { return func(h *Handler) { h.idem = s } }

// New returns a Handler. verify authenticates access tokens (the auth service's VerifyAccessToken).
func New(svc Appointments, verify httpx.TokenVerifier, opts ...Option) *Handler {
	h := &Handler{svc: svc, verify: verify}
	for _, o := range opts {
		o(h)
	}
	return h
}

// Mount registers the appointments routes. Role and facility checks live in the service.
func (h *Handler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	idem := func(next http.Handler) http.Handler { return next }
	if h.idem != nil {
		idem = idempotency.Middleware(h.idem)
	}
	mux.Handle("GET /api/v1/appointments", auth(http.HandlerFunc(h.list)))
	mux.Handle("POST /api/v1/appointments", auth(idem(http.HandlerFunc(h.create))))
	mux.Handle("GET /api/v1/appointments/counts", auth(http.HandlerFunc(h.counts)))
	mux.Handle("GET /api/v1/appointments/{id}", auth(http.HandlerFunc(h.get)))
	mux.Handle("PATCH /api/v1/appointments/{id}", auth(http.HandlerFunc(h.update)))
	mux.Handle("DELETE /api/v1/appointments/{id}", auth(http.HandlerFunc(h.cancel)))
}

// --- bodies (mirror api/openapi.yaml) ---

type personBody struct {
	ID       string `json:"id"`
	FullName string `json:"full_name"`
}

type patientBody struct {
	ID        string `json:"id"`
	FullName  string `json:"full_name"`
	MRN       string `json:"mrn"`
	BirthDate string `json:"birth_date"`
	Sex       string `json:"sex"`
}

type appointmentBody struct {
	ID                string                   `json:"id"`
	BookingCode       *string                  `json:"booking_code"`
	Doctor            personBody               `json:"doctor"`
	Patient           *patientBody             `json:"patient"`
	RequestedPatient  *domain.RequestedPatient `json:"requested_patient"`
	StartsAt          string                   `json:"starts_at"`
	EndsAt            string                   `json:"ends_at"`
	Date              string                   `json:"date"`
	Time              string                   `json:"time"`
	Minutes           int                      `json:"minutes"`
	Kind              string                   `json:"kind"`
	VisitType         string                   `json:"visit_type"`
	Status            string                   `json:"status"`
	Reason            string                   `json:"reason"`
	Note              string                   `json:"note"`
	Room              *string                  `json:"room"`
	Source            string                   `json:"source"`
	ReminderRequested bool                     `json:"reminder_requested"`
	CheckedInAt       *string                  `json:"checked_in_at"`
	CreatedAt         string                   `json:"created_at"`
	UpdatedAt         string                   `json:"updated_at"`
}

type eventBody struct {
	Status string      `json:"status"`
	At     string      `json:"at"`
	Actor  *personBody `json:"actor"`
}

type detailBody struct {
	appointmentBody
	Events []eventBody `json:"events"`
}

type resultBody struct {
	Appointment appointmentBody `json:"appointment"`
	Warnings    []string        `json:"warnings"`
}

type createRequest struct {
	DoctorID          string `json:"doctor_id"`
	PatientID         string `json:"patient_id"`
	StartsAt          string `json:"starts_at"`
	Minutes           int    `json:"minutes"`
	Kind              string `json:"kind"`
	VisitType         string `json:"visit_type"`
	Reason            string `json:"reason"`
	Note              string `json:"note"`
	ReminderRequested bool   `json:"reminder_requested"`
}

type patchRequest struct {
	DoctorID *string `json:"doctor_id"`
	StartsAt *string `json:"starts_at"`
	Minutes  *int    `json:"minutes"`
	Reason   *string `json:"reason"`
	Note     *string `json:"note"`
}

func rfc3339(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func toBody(a domain.Appointment) appointmentBody {
	b := appointmentBody{
		ID: a.ID, BookingCode: optional(a.BookingCode), Doctor: personBody{ID: a.Doctor.ID, FullName: a.Doctor.FullName},
		RequestedPatient: a.RequestedPatient, StartsAt: rfc3339(a.StartsAt), EndsAt: rfc3339(a.EndsAt), Date: a.Date, Time: a.Time,
		Minutes: a.Minutes, Kind: a.Kind, VisitType: a.VisitType, Status: a.Status, Reason: a.Reason, Note: a.Note,
		Room: optional(a.Room), Source: a.Source, ReminderRequested: a.ReminderRequested,
		CreatedAt: rfc3339(a.CreatedAt), UpdatedAt: rfc3339(a.UpdatedAt),
	}
	if a.Patient != nil {
		b.Patient = &patientBody{ID: a.Patient.ID, FullName: a.Patient.FullName, MRN: a.Patient.MRN,
			BirthDate: a.Patient.BirthDate.Format("2006-01-02"), Sex: a.Patient.Sex}
	}
	if a.CheckedInAt != nil {
		s := rfc3339(*a.CheckedInAt)
		b.CheckedInAt = &s
	}
	return b
}

func toResult(r service.Result) resultBody {
	w := r.Warnings
	if w == nil {
		w = []string{}
	}
	return resultBody{Appointment: toBody(r.Appointment), Warnings: w}
}

// --- handlers ---

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	in := service.ListQuery{From: q.Get("from"), To: q.Get("to"), DoctorID: q.Get("doctor_id"), PatientID: q.Get("patient_id"),
		Statuses: splitList(q.Get("status")), Kinds: splitList(q.Get("kind"))}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Data tidak valid.", map[string]string{"limit": "must be a number"})
			return
		}
		in.Limit = n
	}
	if v := q.Get("cursor"); v != "" {
		c, err := decodeCursor(v)
		if err != nil {
			httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Data tidak valid.", map[string]string{"cursor": "malformed"})
			return
		}
		in.Cursor = &c
	}
	page, err := h.svc.List(r.Context(), who, in)
	if err != nil {
		writeError(w, r, err)
		return
	}
	data := make([]appointmentBody, 0, len(page.Appointments))
	for _, a := range page.Appointments {
		data = append(data, toBody(a))
	}
	var next *string
	if page.Next != nil {
		c := encodeCursor(*page.Next)
		next = &c
	}
	writePHI(w, http.StatusOK, map[string]any{"data": data, "next_cursor": next})
}

func (h *Handler) counts(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	days, err := h.svc.Counts(r.Context(), who, q.Get("from"), q.Get("to"), q.Get("doctor_id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	type dayBody struct {
		Date  string `json:"date"`
		Count int    `json:"count"`
	}
	data := make([]dayBody, 0, len(days))
	for _, d := range days {
		data = append(data, dayBody{Date: d.Date, Count: d.Count})
	}
	writePHI(w, http.StatusOK, map[string]any{"data": data})
}

func (h *Handler) create(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req createRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return
	}
	startsAt, fields := parseTime(req.StartsAt, "starts_at", true)
	if len(fields) > 0 {
		writeError(w, r, &domain.ValidationError{Fields: fields})
		return
	}
	res, err := h.svc.Create(r.Context(), who, service.CreateInput{
		DoctorID: req.DoctorID, PatientID: req.PatientID, StartsAt: startsAt, Minutes: req.Minutes, Kind: req.Kind,
		VisitType: req.VisitType, Reason: req.Reason, Note: req.Note, ReminderRequested: req.ReminderRequested,
	})
	if err != nil {
		writeError(w, r, err)
		return
	}
	w.Header().Set("Location", "/api/v1/appointments/"+res.Appointment.ID)
	writePHI(w, http.StatusCreated, toResult(res))
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	d, err := h.svc.Get(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	events := make([]eventBody, 0, len(d.Events))
	for _, e := range d.Events {
		eb := eventBody{Status: e.Status, At: rfc3339(e.At)}
		if e.Actor != nil {
			eb.Actor = &personBody{ID: e.Actor.ID, FullName: e.Actor.FullName}
		}
		events = append(events, eb)
	}
	writePHI(w, http.StatusOK, detailBody{appointmentBody: toBody(d.Appointment), Events: events})
}

func (h *Handler) update(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req patchRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return
	}
	in := service.UpdateInput{DoctorID: req.DoctorID, Minutes: req.Minutes, Reason: req.Reason, Note: req.Note}
	if req.StartsAt != nil {
		t, fields := parseTime(*req.StartsAt, "starts_at", true)
		if len(fields) > 0 {
			writeError(w, r, &domain.ValidationError{Fields: fields})
			return
		}
		in.StartsAt = &t
	}
	res, err := h.svc.Update(r.Context(), who, r.PathValue("id"), in)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePHI(w, http.StatusOK, toResult(res))
}

func (h *Handler) cancel(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	if err := h.svc.Cancel(r.Context(), who, r.PathValue("id"), r.URL.Query().Get("reason")); err != nil {
		writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- helpers ---

func parseTime(s, field string, required bool) (time.Time, map[string]string) {
	if s == "" {
		if required {
			return time.Time{}, map[string]string{field: "required"}
		}
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, map[string]string{field: "must be an RFC 3339 timestamp"}
	}
	return t, nil
}

func splitList(s string) []string {
	if s == "" {
		return nil
	}
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// writePHI keeps patient data out of shared and browser caches.
func writePHI(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, status, v)
}

func writeError(w http.ResponseWriter, r *http.Request, err error) {
	var ve *domain.ValidationError
	var taken *domain.SlotTakenError
	var leave *domain.DoctorOnLeaveError
	var invalid *domain.InvalidTransitionError
	switch {
	case errors.As(err, &invalid):
		httpx.ErrorDetails(w, http.StatusConflict, "invalid_transition", "Status kunjungan tidak dapat diubah dari kondisi saat ini.",
			map[string]string{"from": invalid.From, "to": invalid.To})
	case errors.Is(err, domain.ErrRequestResolved):
		httpx.Error(w, http.StatusConflict, "request_resolved", "Permintaan sudah disetujui, ditolak atau kedaluwarsa.")
	case errors.Is(err, domain.ErrDoctorRequired):
		httpx.Error(w, http.StatusUnprocessableEntity, "doctor_required", "Pilih dokter untuk permintaan ini.")
	case errors.Is(err, domain.ErrPatientRequired):
		httpx.Error(w, http.StatusUnprocessableEntity, "patient_required", "Pasien harus didaftarkan dan dipilih sebelum check-in.")
	case errors.As(err, &ve):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Data tidak valid.", ve.Fields)
	case errors.As(err, &taken):
		httpx.ErrorDetails(w, http.StatusConflict, "slot_taken", "Dokter sudah memiliki jadwal pada waktu tersebut.",
			map[string]string{"conflict_appointment_id": taken.ConflictID, "conflict_time": taken.ConflictTime})
	case errors.As(err, &leave):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "doctor_on_leave", "Dokter sedang cuti pada tanggal tersebut.",
			map[string]string{"leave_until": leave.Until, "leave_type": leave.Type})
	case errors.Is(err, domain.ErrNotFound), errors.Is(err, domain.ErrDoctorNotFound), errors.Is(err, domain.ErrPatientNotFound):
		httpx.Error(w, http.StatusNotFound, "not_found", "Data tidak ditemukan.")
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Anda tidak memiliki akses.")
	case errors.Is(err, domain.ErrNotMovable):
		httpx.Error(w, http.StatusConflict, "not_movable", "Hanya kunjungan berstatus terjadwal yang dapat dipindahkan.")
	case errors.Is(err, domain.ErrNotCancellable):
		httpx.Error(w, http.StatusConflict, "not_cancellable", "Kunjungan sudah berjalan dan tidak dapat dibatalkan.")
	default:
		slog.Error("appointments request failed", "error", err, "path", r.URL.Path)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Terjadi kesalahan pada server.")
	}
}

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// The cursor is opaque to clients: base64url("<unix nanos>|<id>").
func encodeCursor(c domain.Cursor) string {
	return base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf("%d|%s", c.StartsAt.UnixNano(), c.ID)))
}

func decodeCursor(s string) (domain.Cursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return domain.Cursor{}, err
	}
	nanos, id, ok := strings.Cut(string(raw), "|")
	n, perr := strconv.ParseInt(nanos, 10, 64)
	if !ok || perr != nil || !uuidRe.MatchString(id) {
		return domain.Cursor{}, errors.New("malformed cursor")
	}
	return domain.Cursor{StartsAt: time.Unix(0, n).UTC(), ID: id}, nil
}
