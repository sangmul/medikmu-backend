package appointmentshttp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/sangmul/medikmu-backend/internal/appointments/domain"
	"github.com/sangmul/medikmu-backend/internal/appointments/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// Visits is the subset of the appointments service the visit and queue endpoints need.
type Visits interface {
	ListVisits(ctx context.Context, who authctx.Principal, q service.VisitQuery) ([]service.VisitView, error)
	CheckIn(ctx context.Context, who authctx.Principal, id, patientID string) (domain.Appointment, error)
	Call(ctx context.Context, who authctx.Principal, id string) (service.CallResult, error)
	BackFromLab(ctx context.Context, who authctx.Principal, id string) (domain.Appointment, error)
	Complete(ctx context.Context, who authctx.Principal, id string) (domain.Appointment, error)
	SetStatus(ctx context.Context, who authctx.Principal, id, status, reason string) (domain.Appointment, error)
	Board(ctx context.Context, who authctx.Principal, doctorID string) (service.Board, error)
	GetCallSettings(ctx context.Context, who authctx.Principal) (domain.CallSettings, error)
	PutCallSettings(ctx context.Context, who authctx.Principal, c domain.CallSettings) (domain.CallSettings, error)
}

// VisitsHandler serves the day-of-visit endpoints: /visits, /queue and POST /appointments/{id}/status.
type VisitsHandler struct {
	svc    Visits
	verify httpx.TokenVerifier
}

// NewVisits returns a VisitsHandler. verify authenticates access tokens.
func NewVisits(svc Visits, verify httpx.TokenVerifier) *VisitsHandler {
	return &VisitsHandler{svc: svc, verify: verify}
}

// Mount registers the routes. Role and facility checks live in the service.
func (h *VisitsHandler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	mux.Handle("GET /api/v1/visits", auth(http.HandlerFunc(h.list)))
	mux.Handle("POST /api/v1/visits/{id}/check-in", auth(http.HandlerFunc(h.checkIn)))
	mux.Handle("POST /api/v1/visits/{id}/call", auth(http.HandlerFunc(h.call)))
	mux.Handle("POST /api/v1/visits/{id}/back-from-lab", auth(http.HandlerFunc(h.backFromLab)))
	mux.Handle("POST /api/v1/visits/{id}/complete", auth(http.HandlerFunc(h.complete)))
	mux.Handle("POST /api/v1/appointments/{id}/status", auth(http.HandlerFunc(h.setStatus)))
	mux.Handle("GET /api/v1/queue/board", auth(http.HandlerFunc(h.board)))
	mux.Handle("GET /api/v1/queue/call-settings", auth(http.HandlerFunc(h.getSettings)))
	mux.Handle("PUT /api/v1/queue/call-settings", auth(http.HandlerFunc(h.putSettings)))
}

// --- bodies (mirror api/openapi.yaml) ---

type visitPatientBody struct {
	patientBody
	Allergies []string `json:"allergies"`
}

type vitalsBody struct {
	Recorded   bool     `json:"recorded"`
	WeightKg   *float64 `json:"weight_kg"`
	MeasuredAt *string  `json:"measured_at"`
	MeasuredBy *string  `json:"measured_by"`
}

type visitBody struct {
	ID               string                   `json:"id"`
	Doctor           personBody               `json:"doctor"`
	Patient          *visitPatientBody        `json:"patient"`
	RequestedPatient *domain.RequestedPatient `json:"requested_patient"`
	StartsAt         string                   `json:"starts_at"`
	Time             string                   `json:"time"`
	Minutes          int                      `json:"minutes"`
	Kind             string                   `json:"kind"`
	Status           string                   `json:"status"`
	Reason           string                   `json:"reason"`
	CheckedInAt      *string                  `json:"checked_in_at"`
	CalledAt         *string                  `json:"called_at"`
	CallCount        int                      `json:"call_count"`
	WaitMinutes      *int                     `json:"wait_minutes"`
	Vitals           vitalsBody               `json:"vitals"`
	Labs             struct {
		Pending int `json:"pending"`
		Total   int `json:"total"`
	} `json:"labs"`
}

type visitStateBody struct {
	ID          string  `json:"id"`
	Status      string  `json:"status"`
	CheckedInAt *string `json:"checked_in_at"`
	CalledAt    *string `json:"called_at"`
	CallCount   int     `json:"call_count"`
	CompletedAt *string `json:"completed_at"`
}

type announcementBody struct {
	Speech    string `json:"speech"`
	Screen    string `json:"screen"`
	ShortName string `json:"short_name"`
	Repeat    int    `json:"repeat"`
}

type callBody struct {
	visitStateBody
	CallSeq      int64            `json:"call_seq"`
	Announcement announcementBody `json:"announcement"`
}

type boardEntryBody struct {
	ID         string `json:"id"`
	ShortName  string `json:"short_name"`
	DoctorName string `json:"doctor_name"`
	Time       string `json:"time,omitempty"`
	Status     string `json:"status,omitempty"`
}

type boardCallBody struct {
	ID         string `json:"id"`
	ShortName  string `json:"short_name"`
	DoctorName string `json:"doctor_name"`
	Screen     string `json:"screen"`
	Speech     string `json:"speech"`
	CalledAt   string `json:"called_at"`
	CallSeq    int64  `json:"call_seq"`
	Repeat     int    `json:"repeat"`
}

type boardBody struct {
	Date       string           `json:"date"`
	NowCalling *boardCallBody   `json:"now_calling"`
	Waiting    []boardEntryBody `json:"waiting"`
	InRoom     []boardEntryBody `json:"in_room"`
}

type settingsBody struct {
	SpeechTemplate string `json:"speech_template"`
	ScreenTemplate string `json:"screen_template"`
	Room           string `json:"room"`
	Repeat         int    `json:"repeat"`
}

func toState(a domain.Appointment) visitStateBody {
	b := visitStateBody{ID: a.ID, Status: a.Status, CallCount: a.CallCount}
	if a.CheckedInAt != nil {
		s := rfc3339(*a.CheckedInAt)
		b.CheckedInAt = &s
	}
	if a.CalledAt != nil {
		s := rfc3339(*a.CalledAt)
		b.CalledAt = &s
	}
	if a.CompletedAt != nil {
		s := rfc3339(*a.CompletedAt)
		b.CompletedAt = &s
	}
	return b
}

func toVisit(v service.VisitView) visitBody {
	a := v.Appointment
	st := toState(a)
	b := visitBody{
		ID: a.ID, Doctor: personBody{ID: a.Doctor.ID, FullName: a.Doctor.FullName}, RequestedPatient: a.RequestedPatient,
		StartsAt: rfc3339(a.StartsAt), Time: a.Time, Minutes: a.Minutes, Kind: a.Kind, Status: a.Status, Reason: a.Reason,
		CheckedInAt: st.CheckedInAt, CalledAt: st.CalledAt, CallCount: a.CallCount, WaitMinutes: v.WaitMinutes,
		Vitals: vitalsBody{Recorded: v.Vitals.Recorded, WeightKg: v.Vitals.WeightKg, MeasuredBy: optional(v.Vitals.MeasuredBy)},
	}
	if v.Vitals.MeasuredAt != nil {
		s := rfc3339(*v.Vitals.MeasuredAt)
		b.Vitals.MeasuredAt = &s
	}
	b.Labs.Pending, b.Labs.Total = v.Labs.Pending, v.Labs.Total
	if a.Patient != nil {
		allergies := a.Patient.Allergies
		if allergies == nil {
			allergies = []string{}
		}
		b.Patient = &visitPatientBody{
			patientBody: patientBody{ID: a.Patient.ID, FullName: a.Patient.FullName, MRN: a.Patient.MRN,
				BirthDate: a.Patient.BirthDate.Format("2006-01-02"), Sex: a.Patient.Sex},
			Allergies: allergies,
		}
	}
	return b
}

// --- handlers ---

func (h *VisitsHandler) list(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	in := service.VisitQuery{Date: q.Get("date"), DoctorID: q.Get("doctor_id"), Statuses: splitList(q.Get("status"))}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Data tidak valid.", map[string]string{"limit": "must be a number"})
			return
		}
		in.Limit = n
	}
	visits, err := h.svc.ListVisits(r.Context(), who, in)
	if err != nil {
		writeError(w, r, err)
		return
	}
	data := make([]visitBody, 0, len(visits))
	for _, v := range visits {
		data = append(data, toVisit(v))
	}
	writePHI(w, http.StatusOK, map[string]any{"data": data})
}

func (h *VisitsHandler) checkIn(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		PatientID string `json:"patient_id"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil && !errors.Is(err, io.EOF) { // the body is optional
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return
	}
	a, err := h.svc.CheckIn(r.Context(), who, r.PathValue("id"), req.PatientID)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePHI(w, http.StatusOK, toState(a))
}

func (h *VisitsHandler) call(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct{}
	if err := httpx.DecodeJSON(w, r, &req); err != nil && !errors.Is(err, io.EOF) {
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return
	}
	res, err := h.svc.Call(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePHI(w, http.StatusOK, callBody{visitStateBody: toState(res.Appointment), CallSeq: res.Appointment.CallSeq,
		Announcement: announcementBody{Speech: res.Announcement.Speech, Screen: res.Announcement.Screen,
			ShortName: res.Announcement.ShortName, Repeat: res.Announcement.Repeat}})
}

func (h *VisitsHandler) backFromLab(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	a, err := h.svc.BackFromLab(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePHI(w, http.StatusOK, toState(a))
}

func (h *VisitsHandler) complete(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	a, err := h.svc.Complete(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePHI(w, http.StatusOK, toState(a))
}

func (h *VisitsHandler) setStatus(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Status string `json:"status"`
		Reason string `json:"reason"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return
	}
	a, err := h.svc.SetStatus(r.Context(), who, r.PathValue("id"), req.Status, req.Reason)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePHI(w, http.StatusOK, toBody(a))
}

func (h *VisitsHandler) board(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	b, err := h.svc.Board(r.Context(), who, r.URL.Query().Get("doctor_id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	body := boardBody{Date: b.Date, Waiting: make([]boardEntryBody, 0, len(b.Waiting)), InRoom: make([]boardEntryBody, 0, len(b.InRoom))}
	for _, e := range b.Waiting {
		body.Waiting = append(body.Waiting, boardEntryBody{ID: e.ID, ShortName: e.ShortName, DoctorName: e.DoctorName, Time: e.Time, Status: e.Status})
	}
	for _, e := range b.InRoom {
		body.InRoom = append(body.InRoom, boardEntryBody{ID: e.ID, ShortName: e.ShortName, DoctorName: e.DoctorName})
	}
	if c := b.NowCalling; c != nil {
		body.NowCalling = &boardCallBody{ID: c.ID, ShortName: c.ShortName, DoctorName: c.DoctorName, Screen: c.Screen, Speech: c.Speech,
			CalledAt: rfc3339(c.CalledAt), CallSeq: c.CallSeq, Repeat: c.Repeat}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		writeError(w, r, err)
		return
	}
	sum := sha256.Sum256(raw)
	etag := `"` + hex.EncodeToString(sum[:12]) + `"`
	// The board holds short names only, so a revalidating cache is fine; it must revalidate every time.
	w.Header().Set("Cache-Control", "private, no-cache")
	w.Header().Set("ETag", etag)
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(append(raw, '\n'))
}

// etagMatches implements the weak comparison of If-None-Match: a list of tags, W/ prefixes ignored, or "*".
func etagMatches(header, etag string) bool {
	for _, t := range strings.Split(header, ",") {
		t = strings.TrimPrefix(strings.TrimSpace(t), "W/")
		if t == "*" || t == etag {
			return true
		}
	}
	return false
}

func (h *VisitsHandler) getSettings(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	c, err := h.svc.GetCallSettings(r.Context(), who)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePHI(w, http.StatusOK, settingsBody(c))
}

func (h *VisitsHandler) putSettings(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req settingsBody
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return
	}
	c, err := h.svc.PutCallSettings(r.Context(), who, domain.CallSettings(req))
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePHI(w, http.StatusOK, settingsBody(c))
}
