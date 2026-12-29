package appointmentshttp

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/appointments/domain"
	"github.com/sangmul/medikmu-backend/internal/appointments/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// Requests is the subset of the appointments service the appointment-request endpoints need.
type Requests interface {
	ListRequests(ctx context.Context, who authctx.Principal, q service.RequestQuery) (service.RequestPage, error)
	ApproveRequest(ctx context.Context, who authctx.Principal, id string, in service.ApproveInput) (service.ApproveResult, error)
	DeclineRequest(ctx context.Context, who authctx.Principal, id, reason string) (domain.Request, error)
}

// RequestsHandler serves /appointment-requests.
type RequestsHandler struct {
	svc    Requests
	verify httpx.TokenVerifier
}

// NewRequests returns a RequestsHandler. verify authenticates access tokens.
func NewRequests(svc Requests, verify httpx.TokenVerifier) *RequestsHandler {
	return &RequestsHandler{svc: svc, verify: verify}
}

// Mount registers the routes. Role and facility checks live in the service.
func (h *RequestsHandler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	mux.Handle("GET /api/v1/appointment-requests", auth(http.HandlerFunc(h.list)))
	mux.Handle("POST /api/v1/appointment-requests/{id}/approve", auth(http.HandlerFunc(h.approve)))
	mux.Handle("POST /api/v1/appointment-requests/{id}/decline", auth(http.HandlerFunc(h.decline)))
}

// --- bodies (mirror api/openapi.yaml) ---

type requestBody struct {
	ID                string                  `json:"id"`
	Status            string                  `json:"status"`
	RequestedPatient  requestedPatientSummary `json:"requested_patient"`
	Doctor            *personBody             `json:"doctor"`
	PreferredStartsAt string                  `json:"preferred_starts_at"`
	Date              string                  `json:"date"`
	Time              string                  `json:"time"`
	VisitType         string                  `json:"visit_type"`
	Reason            string                  `json:"reason"`
	WhyRequest        string                  `json:"why_request"`
	ContactPhone      string                  `json:"contact_phone"`
	CreatedAt         string                  `json:"created_at"`
}

// requestedPatientSummary is the snapshot without the phone: the phone is contact_phone.
type requestedPatientSummary struct {
	FullName       string  `json:"full_name"`
	BirthDate      string  `json:"birth_date"`
	Sex            string  `json:"sex"`
	FamilyMemberID *string `json:"family_member_id,omitempty"`
}

func toRequestBody(r domain.Request) requestBody {
	b := requestBody{
		ID: r.ID, Status: r.Status, PreferredStartsAt: rfc3339(r.PreferredStartsAt), Date: r.Date, Time: r.Time,
		VisitType: r.VisitType, Reason: r.Reason, WhyRequest: r.WhyRequest, ContactPhone: r.ContactPhone,
		CreatedAt: rfc3339(r.CreatedAt),
		RequestedPatient: requestedPatientSummary{FullName: r.Patient.FullName, BirthDate: r.Patient.BirthDate, Sex: r.Patient.Sex,
			FamilyMemberID: optional(r.Patient.FamilyMemberID)},
	}
	if r.Doctor != nil {
		b.Doctor = &personBody{ID: r.Doctor.ID, FullName: r.Doctor.FullName}
	}
	return b
}

type approveRequestBody struct {
	DoctorID  *string `json:"doctor_id"`
	StartsAt  *string `json:"starts_at"`
	Minutes   *int    `json:"minutes"`
	PatientID *string `json:"patient_id"`
}

type declineRequestBody struct {
	Reason *string `json:"reason"`
}

// --- handlers ---

func (h *RequestsHandler) list(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	in := service.RequestQuery{Status: q.Get("status")}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Data tidak valid.", map[string]string{"limit": "must be a number"})
			return
		}
		in.Limit = n
	}
	if v := q.Get("cursor"); v != "" {
		c, err := decodeRequestCursor(v)
		if err != nil {
			httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Data tidak valid.", map[string]string{"cursor": "malformed"})
			return
		}
		in.Cursor = &c
	}
	page, err := h.svc.ListRequests(r.Context(), who, in)
	if err != nil {
		writeError(w, r, err)
		return
	}
	data := make([]requestBody, 0, len(page.Requests))
	for _, rq := range page.Requests {
		data = append(data, toRequestBody(rq))
	}
	var next *string
	if page.Next != nil {
		c := encodeRequestCursor(*page.Next)
		next = &c
	}
	writePHI(w, http.StatusOK, map[string]any{"data": data, "next_cursor": next, "pending_total": page.PendingTotal})
}

func (h *RequestsHandler) approve(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req approveRequestBody
	if err := httpx.DecodeJSON(w, r, &req); err != nil && !errors.Is(err, io.EOF) { // an empty body means all defaults
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return
	}
	in := service.ApproveInput{}
	if req.DoctorID != nil {
		in.DoctorID = *req.DoctorID
	}
	if req.PatientID != nil {
		in.PatientID = *req.PatientID
	}
	if req.Minutes != nil {
		in.Minutes = *req.Minutes
	}
	if req.StartsAt != nil {
		t, fields := parseTime(*req.StartsAt, "starts_at", true)
		if len(fields) > 0 {
			writeError(w, r, &domain.ValidationError{Fields: fields})
			return
		}
		in.StartsAt = &t
	}
	res, err := h.svc.ApproveRequest(r.Context(), who, r.PathValue("id"), in)
	if err != nil {
		writeError(w, r, err)
		return
	}
	warnings := res.Warnings
	if warnings == nil {
		warnings = []string{}
	}
	resolvedAt := ""
	if res.Request.ResolvedAt != nil {
		resolvedAt = rfc3339(*res.Request.ResolvedAt)
	}
	writePHI(w, http.StatusCreated, map[string]any{
		"request": map[string]any{"id": res.Request.ID, "status": res.Request.Status, "resolved_at": resolvedAt,
			"appointment_id": res.Appointment.ID},
		"appointment": map[string]any{"id": res.Appointment.ID, "status": res.Appointment.Status, "source": res.Appointment.Source,
			"starts_at": rfc3339(res.Appointment.StartsAt), "booking_code": optional(res.Appointment.BookingCode)},
		"warnings": warnings,
	})
}

func (h *RequestsHandler) decline(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req declineRequestBody
	if err := httpx.DecodeJSON(w, r, &req); err != nil && !errors.Is(err, io.EOF) {
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return
	}
	reason := ""
	if req.Reason != nil {
		reason = *req.Reason
	}
	done, err := h.svc.DeclineRequest(r.Context(), who, r.PathValue("id"), reason)
	if err != nil {
		writeError(w, r, err)
		return
	}
	resolvedAt := ""
	if done.ResolvedAt != nil {
		resolvedAt = rfc3339(*done.ResolvedAt)
	}
	writePHI(w, http.StatusOK, map[string]any{"id": done.ID, "status": done.Status, "resolved_at": resolvedAt})
}

// The cursor is opaque to clients: base64url("<unix nanos of created_at>|<id>").
func encodeRequestCursor(c domain.RequestCursor) string {
	return base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf("%d|%s", c.CreatedAt.UnixNano(), c.ID)))
}

func decodeRequestCursor(s string) (domain.RequestCursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return domain.RequestCursor{}, err
	}
	nanos, id, ok := strings.Cut(string(raw), "|")
	n, perr := strconv.ParseInt(nanos, 10, 64)
	if !ok || perr != nil || !uuidRe.MatchString(id) {
		return domain.RequestCursor{}, errors.New("malformed cursor")
	}
	return domain.RequestCursor{CreatedAt: time.Unix(0, n).UTC(), ID: id}, nil
}
