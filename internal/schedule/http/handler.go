// Package schedulehttp exposes the schedule module (hours, leave, availability, slots) over HTTP.
package schedulehttp

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/schedule/domain"
	"github.com/sangmul/medikmu-backend/internal/schedule/service"
	"github.com/sangmul/medikmu-backend/internal/schedule/slots"
)

// Schedule is the subset of the schedule service the HTTP layer needs.
type Schedule interface {
	GetHours(ctx context.Context, who authctx.Principal, userID string) (service.HoursView, error)
	SetHours(ctx context.Context, who authctx.Principal, userID string, in []service.HourInput) (service.HoursView, error)
	ListLeaves(ctx context.Context, who authctx.Principal, userID string, q service.LeaveQuery) ([]domain.Leave, error)
	CreateLeave(ctx context.Context, who authctx.Principal, userID string, in service.LeaveInput) (service.LeaveResult, error)
	DeleteLeave(ctx context.Context, who authctx.Principal, id string) error
	Availability(ctx context.Context, who authctx.Principal, userID, from, to string) (service.Availability, error)
	Slots(ctx context.Context, who authctx.Principal, userID, date string, minutes int) (service.SlotsResult, error)
}

// Handler serves the schedule endpoints.
type Handler struct {
	svc    Schedule
	verify httpx.TokenVerifier
}

// New returns a Handler. verify authenticates access tokens (the auth service's VerifyAccessToken).
func New(svc Schedule, verify httpx.TokenVerifier) *Handler {
	return &Handler{svc: svc, verify: verify}
}

// Mount registers the schedule routes. Role and facility checks live in the service.
func (h *Handler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	mux.Handle("GET /api/v1/doctors/{userId}/hours", auth(http.HandlerFunc(h.getHours)))
	mux.Handle("PUT /api/v1/doctors/{userId}/hours", auth(http.HandlerFunc(h.putHours)))
	mux.Handle("GET /api/v1/doctors/{userId}/leaves", auth(http.HandlerFunc(h.listLeaves)))
	mux.Handle("POST /api/v1/doctors/{userId}/leaves", auth(http.HandlerFunc(h.createLeave)))
	mux.Handle("DELETE /api/v1/leaves/{id}", auth(http.HandlerFunc(h.deleteLeave)))
	mux.Handle("GET /api/v1/doctors/{userId}/availability", auth(http.HandlerFunc(h.availability)))
	mux.Handle("GET /api/v1/doctors/{userId}/slots", auth(http.HandlerFunc(h.slots)))
}

// --- bodies (mirror api/openapi.yaml) ---

type hourBody struct {
	Weekday   int     `json:"weekday"`
	StartTime string  `json:"start_time"`
	EndTime   string  `json:"end_time"`
	Room      *string `json:"room"`
}

type hoursRequest struct {
	Hours []hourBody `json:"hours"`
}

type hoursResponse struct {
	Timezone             string     `json:"timezone"`
	Hours                []hourBody `json:"hours"`
	AffectedAppointments *int       `json:"affected_appointments_count,omitempty"`
}

type leaveBody struct {
	ID        string `json:"id"`
	DoctorID  string `json:"doctor_id"`
	FromDate  string `json:"from_date"`
	ToDate    string `json:"to_date"`
	Type      string `json:"type"`
	Note      string `json:"note"`
	CreatedAt string `json:"created_at"`
}

type leaveRequest struct {
	FromDate string `json:"from_date"`
	ToDate   string `json:"to_date"`
	Type     string `json:"type"`
	Note     string `json:"note"`
}

type affectedBody struct {
	ID          string `json:"id"`
	Date        string `json:"date"`
	Time        string `json:"time"`
	Minutes     int    `json:"minutes"`
	PatientName string `json:"patient_name"`
	Reason      string `json:"reason"`
	Status      string `json:"status"`
}

type leaveRef struct {
	ID     string `json:"id,omitempty"`
	Type   string `json:"type"`
	ToDate string `json:"to_date"`
}

type dayHour struct {
	StartTime string `json:"start_time"`
	EndTime   string `json:"end_time"`
}

type dayBody struct {
	Date        string    `json:"date"`
	Working     bool      `json:"working"`
	Leave       *leaveRef `json:"leave"`
	Hours       []dayHour `json:"hours"`
	FreeSlots   int       `json:"free_slots"`
	BookedSlots int       `json:"booked_slots"`
}

type slotBody struct {
	Time      string `json:"time"`
	StartsAt  string `json:"starts_at"`
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
}

type slotsResponse struct {
	Date        string     `json:"date"`
	Timezone    string     `json:"timezone"`
	DoctorID    string     `json:"doctor_id"`
	Working     bool       `json:"working"`
	Leave       *leaveRef  `json:"leave"`
	Hours       []hourBody `json:"hours"`
	SlotMinutes int        `json:"slot_minutes"`
	Minutes     int        `json:"minutes"`
	Slots       []slotBody `json:"slots"`
}

func rfc3339(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func toHourBodies(hs []slots.HourRange) []hourBody {
	out := make([]hourBody, 0, len(hs))
	for _, h := range hs {
		b := hourBody{Weekday: h.Weekday, StartTime: slots.Clock(h.StartMin), EndTime: slots.Clock(h.EndMin)}
		if h.Room != "" {
			r := h.Room
			b.Room = &r
		}
		out = append(out, b)
	}
	return out
}

func toLeave(l domain.Leave) leaveBody {
	return leaveBody{ID: l.ID, DoctorID: l.DoctorID, FromDate: l.From, ToDate: l.To, Type: l.Type, Note: l.Note, CreatedAt: rfc3339(l.CreatedAt)}
}

func toLeaveRef(l *slots.Leave) *leaveRef {
	if l == nil {
		return nil
	}
	return &leaveRef{ID: l.ID, Type: l.Type, ToDate: l.To}
}

// --- handlers ---

func (h *Handler) getHours(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	v, err := h.svc.GetHours(r.Context(), who, r.PathValue("userId"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, hoursResponse{Timezone: v.Timezone, Hours: toHourBodies(v.Hours)})
}

func (h *Handler) putHours(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req hoursRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return
	}
	in := make([]service.HourInput, 0, len(req.Hours))
	for _, b := range req.Hours {
		hi := service.HourInput{Weekday: b.Weekday, Start: b.StartTime, End: b.EndTime}
		if b.Room != nil {
			hi.Room = *b.Room
		}
		in = append(in, hi)
	}
	v, err := h.svc.SetHours(r.Context(), who, r.PathValue("userId"), in)
	if err != nil {
		writeError(w, r, err)
		return
	}
	n := v.AffectedAppointments
	writeJSON(w, http.StatusOK, hoursResponse{Timezone: v.Timezone, Hours: toHourBodies(v.Hours), AffectedAppointments: &n})
}

func (h *Handler) listLeaves(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	in := service.LeaveQuery{From: q.Get("from"), To: q.Get("to")}
	if v := q.Get("include_past"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			httpx.Error(w, http.StatusBadRequest, "invalid_request", "Parameter include_past harus true atau false.")
			return
		}
		in.IncludePast = b
	}
	ls, err := h.svc.ListLeaves(r.Context(), who, r.PathValue("userId"), in)
	if err != nil {
		writeError(w, r, err)
		return
	}
	data := make([]leaveBody, 0, len(ls))
	for _, l := range ls {
		data = append(data, toLeave(l))
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data})
}

func (h *Handler) createLeave(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req leaveRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return
	}
	res, err := h.svc.CreateLeave(r.Context(), who, r.PathValue("userId"),
		service.LeaveInput{From: req.FromDate, To: req.ToDate, Type: req.Type, Note: req.Note})
	if err != nil {
		writeError(w, r, err)
		return
	}
	affected := make([]affectedBody, 0, len(res.Affected))
	for _, a := range res.Affected {
		affected = append(affected, affectedBody(a))
	}
	writeJSON(w, http.StatusCreated, map[string]any{"leave": toLeave(res.Leave), "affected_appointments": affected})
}

func (h *Handler) deleteLeave(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	if err := h.svc.DeleteLeave(r.Context(), who, r.PathValue("id")); err != nil {
		writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) availability(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	a, err := h.svc.Availability(r.Context(), who, r.PathValue("userId"), q.Get("from"), q.Get("to"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	days := make([]dayBody, 0, len(a.Days))
	for _, d := range a.Days {
		hs := make([]dayHour, 0, len(d.Hours))
		for _, h := range d.Hours {
			hs = append(hs, dayHour{StartTime: slots.Clock(h.StartMin), EndTime: slots.Clock(h.EndMin)})
		}
		days = append(days, dayBody{Date: d.Date, Working: d.Working, Leave: toLeaveRef(d.Leave), Hours: hs,
			FreeSlots: d.FreeSlots, BookedSlots: d.BookedSlots})
	}
	writeJSON(w, http.StatusOK, map[string]any{"timezone": a.Timezone, "doctor_id": a.DoctorID, "days": days})
}

func (h *Handler) slots(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	minutes := 0
	if v := q.Get("minutes"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Data tidak valid.", map[string]string{"minutes": "harus berupa angka"})
			return
		}
		minutes = n
	}
	res, err := h.svc.Slots(r.Context(), who, r.PathValue("userId"), q.Get("date"), minutes)
	if err != nil {
		writeError(w, r, err)
		return
	}
	ss := make([]slotBody, 0, len(res.Day.Slots))
	for _, s := range res.Day.Slots {
		ss = append(ss, slotBody{Time: s.Time, StartsAt: rfc3339(s.StartsAt), Available: s.Available, Reason: s.Reason})
	}
	writeJSON(w, http.StatusOK, slotsResponse{
		Date: res.Day.Date, Timezone: res.Timezone, DoctorID: res.DoctorID, Working: res.Day.Working,
		Leave: toLeaveRef(res.Day.Leave), Hours: toHourBodies(res.Day.Hours), SlotMinutes: res.SlotMinutes,
		Minutes: res.Minutes, Slots: ss,
	})
}

// --- helpers ---

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, status, v)
}

func writeError(w http.ResponseWriter, r *http.Request, err error) {
	var ve *domain.ValidationError
	var oe *domain.LeaveOverlapError
	switch {
	case errors.As(err, &ve):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Data tidak valid.", ve.Fields)
	case errors.As(err, &oe):
		httpx.ErrorDetails(w, http.StatusConflict, "leave_overlap", "Cuti tumpang tindih dengan cuti yang sudah ada.",
			map[string]string{"overlaps_from": oe.From, "overlaps_to": oe.To})
	case errors.Is(err, domain.ErrNotFound):
		httpx.Error(w, http.StatusNotFound, "not_found", "Data tidak ditemukan.")
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Anda tidak memiliki akses.")
	default:
		slog.Error("schedule request failed", "error", err, "path", r.URL.Path)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Terjadi kesalahan pada server.")
	}
}
