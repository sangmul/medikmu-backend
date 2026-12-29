package appointmentshttp

import (
	"context"
	"errors"
	"hash/fnv"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/sangmul/medikmu-backend/internal/appointments/domain"
	"github.com/sangmul/medikmu-backend/internal/appointments/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/idempotency"
)

// Bookings is the subset of the appointments service the patient app's /bookings endpoints need.
type Bookings interface {
	CreateBooking(ctx context.Context, who authctx.Principal, in service.BookingInput) (service.BookingView, error)
	ListBookings(ctx context.Context, who authctx.Principal, q service.BookingQuery) (service.BookingPage, error)
	GetBooking(ctx context.Context, who authctx.Principal, id string) (service.BookingView, error)
	CancelBooking(ctx context.Context, who authctx.Principal, id, reason string) (service.BookingView, error)
	CheckInBooking(ctx context.Context, who authctx.Principal, id, method string) (service.BookingView, error)
	BookingQueue(ctx context.Context, who authctx.Principal, id string) (service.QueueView, error)
}

// BookingsHandler serves /bookings.
type BookingsHandler struct {
	svc    Bookings
	verify httpx.TokenVerifier
	idem   idempotency.Store
}

// BookingsOption configures a BookingsHandler.
type BookingsOption func(*BookingsHandler)

// WithBookingIdempotency stores the Idempotency-Key of POST /bookings. Without a store the key is required but not replayed.
func WithBookingIdempotency(s idempotency.Store) BookingsOption {
	return func(h *BookingsHandler) { h.idem = s }
}

// NewBookings returns a BookingsHandler.
func NewBookings(svc Bookings, verify httpx.TokenVerifier, opts ...BookingsOption) *BookingsHandler {
	h := &BookingsHandler{svc: svc, verify: verify}
	for _, o := range opts {
		o(h)
	}
	return h
}

// Mount registers the routes. Ownership checks live in the service.
func (h *BookingsHandler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	idem := func(next http.Handler) http.Handler { return next }
	if h.idem != nil {
		idem = idempotency.Middleware(h.idem)
	}
	mux.Handle("POST /api/v1/bookings", auth(requireKey(idem(http.HandlerFunc(h.create)))))
	mux.Handle("GET /api/v1/bookings", auth(http.HandlerFunc(h.list)))
	mux.Handle("GET /api/v1/bookings/{id}", auth(http.HandlerFunc(h.get)))
	mux.Handle("PATCH /api/v1/bookings/{id}/cancel", auth(http.HandlerFunc(h.cancel)))
	mux.Handle("POST /api/v1/bookings/{id}/check-in", auth(http.HandlerFunc(h.checkIn)))
	mux.Handle("GET /api/v1/bookings/{id}/queue", auth(http.HandlerFunc(h.queue)))
}

func requireKey(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(idempotency.Header) == "" {
			httpx.Error(w, http.StatusBadRequest, "idempotency_key_missing", "Header Idempotency-Key wajib diisi.")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// --- bodies (mirror api/openapi.yaml) ---

type bookingDoctor struct {
	ID         string        `json:"id"`
	Name       string        `json:"name"`
	AvatarTone string        `json:"avatar_tone"`
	Specialty  *bookingLabel `json:"specialty,omitempty"`
}

type bookingLabel struct {
	Code  string `json:"code"`
	Label string `json:"label"`
}

type bookingFacility struct {
	ID      string  `json:"id"`
	Name    string  `json:"name"`
	Address string  `json:"address"`
	Phone   *string `json:"phone,omitempty"`
}

type bookingMember struct {
	ID       string `json:"id"`
	FullName string `json:"full_name"`
}

type bookingCheckIn struct {
	OpensAt   string  `json:"opens_at"`
	Available bool    `json:"available"`
	QRPayload *string `json:"qr_payload,omitempty"`
}

type queueBody struct {
	BookingID  string `json:"booking_id"`
	State      string `json:"state"`
	Position   int    `json:"position"`
	Ahead      int    `json:"ahead"`
	WaitMinute int    `json:"estimated_wait_minutes"`
	UpdatedAt  string `json:"updated_at"`
}

type bookingBody struct {
	ID           string          `json:"id"`
	Code         string          `json:"code"`
	Status       string          `json:"status"`
	VisitType    string          `json:"visit_type"`
	StartsAt     string          `json:"starts_at"`
	EndsAt       string          `json:"ends_at"`
	Timezone     string          `json:"timezone"`
	ReasonCode   *string         `json:"reason_code"`
	Reason       string          `json:"reason"`
	ReasonNote   string          `json:"reason_note"`
	Fee          *int64          `json:"fee"`
	Doctor       bookingDoctor   `json:"doctor"`
	Facility     bookingFacility `json:"facility"`
	FamilyMember bookingMember   `json:"family_member"`
	CheckIn      bookingCheckIn  `json:"check_in"`
	CanCancel    bool            `json:"can_cancel"`
	SharedNote   *string         `json:"shared_note"`
	CreatedAt    string          `json:"created_at"`
	Queue        *queueBody      `json:"queue,omitempty"`
}

type bookingSummary struct {
	ID           string          `json:"id"`
	Code         string          `json:"code"`
	Status       string          `json:"status"`
	VisitType    string          `json:"visit_type"`
	StartsAt     string          `json:"starts_at"`
	Reason       string          `json:"reason"`
	ReasonNote   string          `json:"reason_note"`
	Doctor       bookingDoctor   `json:"doctor"`
	Facility     bookingFacility `json:"facility"`
	FamilyMember bookingMember   `json:"family_member"`
	CheckIn      bookingCheckIn  `json:"check_in"`
	CanCancel    bool            `json:"can_cancel"`
}

var avatarTones = [...]string{"teal", "indigo", "coral", "amber"}

const avatarToneCount uint32 = 4

// avatarTone is stable per doctor and the same as the directory's: a hash of the public doctor id.
func avatarTone(profileID string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(profileID))
	return avatarTones[h.Sum32()%avatarToneCount]
}

func apiVisitType(t string) string {
	if t == domain.VisitVideo {
		return "video"
	}
	return "in_person"
}

func iso(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func toQueue(q service.QueueView) queueBody {
	return queueBody{BookingID: q.BookingID, State: q.State, Position: q.Position, Ahead: q.Ahead, WaitMinute: q.WaitMinute, UpdatedAt: iso(q.UpdatedAt)}
}

func memberOf(a domain.Appointment) bookingMember {
	m := bookingMember{ID: a.FamilyMemberID}
	if a.RequestedPatient != nil {
		m.FullName = a.RequestedPatient.FullName
	}
	return m
}

func summaryOf(v service.BookingView) bookingSummary {
	a, d := v.Appointment, v.Doctor
	return bookingSummary{ID: a.ID, Code: a.BookingCode, Status: v.Status, VisitType: apiVisitType(a.VisitType), StartsAt: iso(a.StartsAt), Reason: a.Reason, ReasonNote: a.ReasonNote,
		Doctor:       bookingDoctor{ID: d.ProfileID, Name: d.Name, AvatarTone: avatarTone(d.ProfileID)},
		Facility:     bookingFacility{ID: d.Facility.ID, Name: d.Facility.Name, Address: d.Facility.Address},
		FamilyMember: memberOf(a), CheckIn: bookingCheckIn{OpensAt: iso(v.OpensAt), Available: v.CheckInOpen}, CanCancel: v.CanCancel}
}

func bodyOf(v service.BookingView) bookingBody {
	a, d := v.Appointment, v.Doctor
	b := bookingBody{ID: a.ID, Code: a.BookingCode, Status: v.Status, VisitType: apiVisitType(a.VisitType), StartsAt: iso(a.StartsAt), EndsAt: iso(a.EndsAt),
		Timezone: d.Facility.Timezone, Reason: a.Reason, ReasonNote: a.ReasonNote, Fee: a.FeeAmount,
		Doctor:       bookingDoctor{ID: d.ProfileID, Name: d.Name, AvatarTone: avatarTone(d.ProfileID), Specialty: &bookingLabel{Code: d.Specialty, Label: d.SpecialtyLabel}},
		Facility:     bookingFacility{ID: d.Facility.ID, Name: d.Facility.Name, Address: d.Facility.Address, Phone: &d.Facility.Phone},
		FamilyMember: memberOf(a), CheckIn: bookingCheckIn{OpensAt: iso(v.OpensAt), Available: v.CheckInOpen, QRPayload: &v.QRPayload},
		CanCancel: v.CanCancel, CreatedAt: iso(a.CreatedAt)}
	if a.ReasonCode != "" {
		code := a.ReasonCode
		b.ReasonCode = &code
	}
	if v.Queue != nil {
		q := toQueue(*v.Queue)
		b.Queue = &q
	}
	return b
}

// --- handlers ---

type createBody struct {
	DoctorID       string `json:"doctor_id"`
	FamilyMemberID string `json:"family_member_id"`
	VisitType      string `json:"visit_type"`
	StartsAt       string `json:"starts_at"`
	ReasonCode     string `json:"reason_code"`
	ReasonNote     string `json:"reason_note"`
}

func (h *BookingsHandler) create(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req createBody
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return
	}
	v, err := h.svc.CreateBooking(r.Context(), who, service.BookingInput{DoctorID: req.DoctorID, FamilyMemberID: req.FamilyMemberID, VisitType: req.VisitType,
		StartsAt: req.StartsAt, ReasonCode: req.ReasonCode, ReasonNote: req.ReasonNote})
	if err != nil {
		writeBookingError(w, err)
		return
	}
	writeBooking(w, http.StatusCreated, bodyOf(v))
}

func (h *BookingsHandler) list(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	in := service.BookingQuery{Scope: q.Get("scope"), FamilyMemberID: q.Get("family_member_id"), Cursor: q.Get("cursor")}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n == 0 {
			httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", map[string]string{"limit": "harus berupa angka antara 1 dan 50"})
			return
		}
		in.Limit = n
	}
	page, err := h.svc.ListBookings(r.Context(), who, in)
	if err != nil {
		writeBookingError(w, err)
		return
	}
	data := make([]bookingSummary, len(page.Bookings))
	for i, v := range page.Bookings {
		data[i] = summaryOf(v)
	}
	var next any
	if page.Next != "" {
		next = page.Next
	}
	writeBooking(w, http.StatusOK, map[string]any{"data": data, "next_cursor": next})
}

func (h *BookingsHandler) get(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	v, err := h.svc.GetBooking(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeBookingError(w, err)
		return
	}
	writeBooking(w, http.StatusOK, bodyOf(v))
}

func (h *BookingsHandler) cancel(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Reason string `json:"reason"`
	}
	if r.ContentLength != 0 {
		if err := httpx.DecodeJSON(w, r, &req); err != nil {
			httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
			return
		}
	}
	v, err := h.svc.CancelBooking(r.Context(), who, r.PathValue("id"), req.Reason)
	if err != nil {
		writeBookingError(w, err)
		return
	}
	writeBooking(w, http.StatusOK, bodyOf(v))
}

func (h *BookingsHandler) checkIn(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Method string `json:"method"`
	}
	if r.ContentLength != 0 {
		if err := httpx.DecodeJSON(w, r, &req); err != nil {
			httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
			return
		}
	}
	if req.Method == "" {
		req.Method = domain.CheckInMethodApp
	}
	v, err := h.svc.CheckInBooking(r.Context(), who, r.PathValue("id"), req.Method)
	if err != nil {
		writeBookingError(w, err)
		return
	}
	writeBooking(w, http.StatusOK, bodyOf(v))
}

func (h *BookingsHandler) queue(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q, err := h.svc.BookingQueue(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeBookingError(w, err)
		return
	}
	writeBooking(w, http.StatusOK, toQueue(q))
}

// writeBooking answers with a body that is about one account's health intent: never cached.
func writeBooking(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, status, v)
}

func writeBookingError(w http.ResponseWriter, err error) {
	var ve *domain.ValidationError
	var taken *domain.SlotTakenError
	switch {
	case errors.As(err, &ve):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", ve.Fields)
	case errors.As(err, &taken):
		httpx.Error(w, http.StatusConflict, "slot_taken", "Jadwal ini sudah diambil. Pilih waktu lain.")
	case errors.Is(err, domain.ErrBookingNotFound):
		httpx.Error(w, http.StatusNotFound, "booking_not_found", "Pemesanan tidak ditemukan.")
	case errors.Is(err, domain.ErrDoctorNotFound):
		httpx.Error(w, http.StatusNotFound, "doctor_not_found", "Dokter tidak ditemukan.")
	case errors.Is(err, domain.ErrFamilyMemberNotFound):
		httpx.Error(w, http.StatusNotFound, "family_member_not_found", "Anggota keluarga tidak ditemukan.")
	case errors.Is(err, domain.ErrDuplicateBooking):
		httpx.Error(w, http.StatusConflict, "duplicate_booking", "Sudah ada pemesanan aktif untuk dokter ini pada waktu yang berdekatan.")
	case errors.Is(err, domain.ErrSlotUnavailable):
		httpx.Error(w, http.StatusUnprocessableEntity, "slot_unavailable", "Waktu ini tidak tersedia untuk dokter tersebut.")
	case errors.Is(err, domain.ErrBookingInPast):
		httpx.Error(w, http.StatusUnprocessableEntity, "booking_in_past", "Waktu pemesanan sudah lewat.")
	case errors.Is(err, domain.ErrBookingTooFar):
		httpx.Error(w, http.StatusUnprocessableEntity, "booking_too_far", "Pemesanan maksimal 60 hari ke depan.")
	case errors.Is(err, domain.ErrVisitTypeUnsupported):
		httpx.Error(w, http.StatusUnprocessableEntity, "visit_type_unsupported", "Dokter ini tidak menerima konsultasi video.")
	case errors.Is(err, domain.ErrRateLimited):
		httpx.Error(w, http.StatusTooManyRequests, "rate_limited", "Terlalu banyak pemesanan hari ini. Coba lagi besok.")
	case errors.Is(err, domain.ErrNotCancellable):
		httpx.Error(w, http.StatusConflict, "booking_not_cancellable", "Pemesanan ini sudah tidak dapat dibatalkan.")
	case errors.Is(err, domain.ErrCheckInNotOpen):
		httpx.Error(w, http.StatusConflict, "check_in_not_open", "Check-in belum dibuka.")
	case errors.Is(err, domain.ErrAlreadyCheckedIn):
		httpx.Error(w, http.StatusConflict, "already_checked_in", "Anda sudah check-in.")
	case errors.Is(err, domain.ErrBookingNotActive):
		httpx.Error(w, http.StatusConflict, "booking_not_active", "Pemesanan ini sudah tidak aktif.")
	case errors.Is(err, domain.ErrNotCheckedIn):
		httpx.Error(w, http.StatusConflict, "not_checked_in", "Anda belum check-in.")
	case errors.Is(err, service.ErrBookingsDown):
		httpx.Error(w, http.StatusServiceUnavailable, "unavailable", "Layanan pemesanan belum tersedia.")
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Anda tidak memiliki akses.")
	default:
		slog.Error("booking request failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal", "Terjadi kesalahan pada server.")
	}
}
