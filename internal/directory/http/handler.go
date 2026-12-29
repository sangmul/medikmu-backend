// Package directoryhttp serves the public doctor directory of the patient app (#26) under /directory/doctors. The web's
// staff endpoints already own GET /doctors and GET /doctors/{userId}/slots, so the patient routes live beside them.
package directoryhttp

import (
	"context"
	"errors"
	"hash/fnv"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/directory/domain"
	"github.com/sangmul/medikmu-backend/internal/directory/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// Directory is what the handler needs of the service.
type Directory interface {
	List(ctx context.Context, who authctx.Principal, in service.ListInput) (service.Page, error)
	Specialties(ctx context.Context, who authctx.Principal) ([]domain.Specialty, error)
	Get(ctx context.Context, who authctx.Principal, id string) (service.Detail, error)
	Reviews(ctx context.Context, who authctx.Principal, id string, limit int, cursor string) (service.ReviewPage, error)
	Slots(ctx context.Context, who authctx.Principal, id, from, to, visitType string) (service.SlotsResult, error)
}

// Handler serves the directory.
type Handler struct {
	svc     Directory
	verify  httpx.TokenVerifier
	limiter *httpx.Limiter
}

// Option configures a Handler.
type Option func(*Handler)

// WithLimiter limits every directory route per user (the issue asks for 60 a minute).
func WithLimiter(l *httpx.Limiter) Option { return func(h *Handler) { h.limiter = l } }

// New builds the handler.
func New(svc Directory, verify httpx.TokenVerifier, opts ...Option) *Handler {
	h := &Handler{svc: svc, verify: verify}
	for _, o := range opts {
		o(h)
	}
	return h
}

// Mount registers the routes.
func (h *Handler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	mux.Handle("GET /api/v1/directory/doctors", auth(h.limited(h.list)))
	mux.Handle("GET /api/v1/directory/doctors/specialties", auth(h.limited(h.specialties)))
	mux.Handle("GET /api/v1/directory/doctors/{id}", auth(h.limited(h.get)))
	mux.Handle("GET /api/v1/directory/doctors/{id}/reviews", auth(h.limited(h.reviews)))
	mux.Handle("GET /api/v1/directory/doctors/{id}/slots", auth(h.limited(h.slots)))
}

func (h *Handler) limited(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h.limiter != nil {
			who, _ := authctx.From(r.Context())
			if ok, wait := h.limiter.Allow(who.UserID); !ok {
				w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
				httpx.Error(w, http.StatusTooManyRequests, "too_many_requests", "Terlalu banyak permintaan. Coba lagi sebentar lagi.")
				return
			}
		}
		next(w, r)
	})
}

// --- JSON ---

type specialtyJSON struct {
	Code  string `json:"code"`
	Label string `json:"label"`
}

type facilityJSON struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Address  string `json:"address"`
	Timezone string `json:"timezone"`
}

type summaryJSON struct {
	ID              string        `json:"id"`
	Name            string        `json:"name"`
	ShortName       string        `json:"short_name"`
	Specialty       specialtyJSON `json:"specialty"`
	Facility        facilityJSON  `json:"facility"`
	AvatarURL       *string       `json:"avatar_url"`
	AvatarTone      string        `json:"avatar_tone"`
	Rating          *float64      `json:"rating"`
	ReviewCount     int           `json:"review_count"`
	YearsExperience *int          `json:"years_experience"`
	PatientCount    *int          `json:"patient_count"`
	FeeInPerson     int64         `json:"fee_in_person"`
	FeeVideo        *int64        `json:"fee_video"`
	SupportsVideo   bool          `json:"supports_video"`
	LicenceVerified bool          `json:"licence_verified"`
	NextSlots       []string      `json:"next_slots"`
}

type reviewJSON struct {
	ID        string  `json:"id"`
	Author    string  `json:"author"`
	Rating    float64 `json:"rating"`
	Text      string  `json:"text"`
	CreatedAt string  `json:"created_at"`
}

type detailJSON struct {
	summaryJSON
	About       string       `json:"about"`
	Languages   []string     `json:"languages"`
	SlotMinutes int          `json:"slot_minutes"`
	Reasons     []reasonJSON `json:"reasons"`
	Reviews     []reviewJSON `json:"reviews"`
}

type reasonJSON struct {
	Code  string `json:"code"`
	Label string `json:"label"`
}

var tones = [...]string{"teal", "indigo", "coral", "amber"}

const toneCount uint32 = 4

// shortName drops the credentials after the first comma: "dr. Anindya Prameswari, Sp.A" becomes "dr. Anindya Prameswari".
func shortName(n string) string {
	if i := strings.Index(n, ","); i > 0 {
		return strings.TrimSpace(n[:i])
	}
	return n
}

func toSummary(l service.Listed) summaryJSON {
	h := fnv.New32a()
	_, _ = h.Write([]byte(l.ID))
	next := make([]string, len(l.NextSlots))
	for i, t := range l.NextSlots {
		next[i] = t.UTC().Format(time.RFC3339)
	}
	out := summaryJSON{
		ID: l.ID, Name: l.Name, ShortName: shortName(l.Name),
		Specialty:  specialtyJSON{Code: l.Specialty, Label: domain.SpecialtyLabels[l.Specialty]},
		Facility:   facilityJSON{ID: l.Facility.ID, Name: l.Facility.Name, Address: l.Facility.Address, Timezone: l.Facility.Timezone},
		AvatarTone: tones[h.Sum32()%toneCount], Rating: l.Rating, ReviewCount: l.ReviewCount, YearsExperience: l.YearsExperience,
		FeeInPerson: l.FeeInPerson, SupportsVideo: l.SupportsVideo(), LicenceVerified: l.LicenceVerified, NextSlots: next,
	}
	if l.SupportsVideo() {
		v := l.FeeVideo
		out.FeeVideo = &v
	}
	return out
}

func toReview(r domain.Review) reviewJSON {
	return reviewJSON{ID: r.ID, Author: r.Author, Rating: float64(r.Rating), Text: r.Text, CreatedAt: r.CreatedAt.UTC().Format(time.RFC3339)}
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// --- handlers ---

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	in := service.ListInput{Query: q.Get("q"), Specialty: q.Get("specialty"), FacilityID: q.Get("facility_id"), Sort: q.Get("sort"), Cursor: q.Get("cursor")}
	for name, dst := range map[string]*bool{"available_today": &in.AvailableToday, "video_only": &in.VideoOnly} {
		if v := q.Get(name); v != "" {
			b, err := strconv.ParseBool(v)
			if err != nil {
				httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", map[string]string{name: "harus true atau false"})
				return
			}
			*dst = b
		}
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n == 0 {
			httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", map[string]string{"limit": "harus berupa angka antara 1 dan 50"})
			return
		}
		in.Limit = n
	}
	page, err := h.svc.List(r.Context(), who, in)
	if err != nil {
		writeError(w, err)
		return
	}
	data := make([]summaryJSON, len(page.Doctors))
	for i, l := range page.Doctors {
		data[i] = toSummary(l)
	}
	w.Header().Set("Cache-Control", "private, max-age=30")
	httpx.JSON(w, http.StatusOK, map[string]any{"data": data, "next_cursor": nullable(page.Next)})
}

func (h *Handler) specialties(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	list, err := h.svc.Specialties(r.Context(), who)
	if err != nil {
		writeError(w, err)
		return
	}
	data := make([]specialtyJSON, len(list))
	for i, s := range list {
		data[i] = specialtyJSON{Code: s.Code, Label: s.Label}
	}
	w.Header().Set("Cache-Control", "private, max-age=30")
	httpx.JSON(w, http.StatusOK, map[string]any{"data": data})
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	d, err := h.svc.Get(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	out := detailJSON{summaryJSON: toSummary(d.Listed), About: d.About, Languages: d.Languages, SlotMinutes: d.SlotMinutes,
		Reasons: make([]reasonJSON, len(domain.Reasons)), Reviews: make([]reviewJSON, len(d.Reviews))}
	for i, rs := range domain.Reasons {
		out.Reasons[i] = reasonJSON{Code: rs.Code, Label: rs.Label}
	}
	for i, rv := range d.Reviews {
		out.Reviews[i] = toReview(rv)
	}
	w.Header().Set("Cache-Control", "private, max-age=30")
	httpx.JSON(w, http.StatusOK, out)
}

func (h *Handler) reviews(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	limit := 0
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n == 0 {
			httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", map[string]string{"limit": "harus berupa angka antara 1 dan 50"})
			return
		}
		limit = n
	}
	page, err := h.svc.Reviews(r.Context(), who, r.PathValue("id"), limit, r.URL.Query().Get("cursor"))
	if err != nil {
		writeError(w, err)
		return
	}
	data := make([]reviewJSON, len(page.Reviews))
	for i, rv := range page.Reviews {
		data[i] = toReview(rv)
	}
	w.Header().Set("Cache-Control", "private, max-age=30")
	httpx.JSON(w, http.StatusOK, map[string]any{"data": data, "next_cursor": nullable(page.Next)})
}

type slotJSON struct {
	StartsAt  string `json:"starts_at"`
	EndsAt    string `json:"ends_at"`
	Available bool   `json:"available"`
}

func (h *Handler) slots(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	res, err := h.svc.Slots(r.Context(), who, r.PathValue("id"), q.Get("from"), q.Get("to"), q.Get("visit_type"))
	if err != nil {
		writeError(w, err)
		return
	}
	type dayJSON struct {
		Date  string     `json:"date"`
		Slots []slotJSON `json:"slots"`
	}
	days := make([]dayJSON, len(res.Days))
	for i, d := range res.Days {
		days[i] = dayJSON{Date: d.Date, Slots: make([]slotJSON, len(d.Slots))}
		for j, s := range d.Slots {
			days[i].Slots[j] = slotJSON{StartsAt: s.StartsAt.UTC().Format(time.RFC3339), EndsAt: s.EndsAt.UTC().Format(time.RFC3339), Available: s.Available}
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, http.StatusOK, map[string]any{"doctor_id": res.DoctorID, "timezone": res.Timezone, "visit_type": res.VisitType, "days": days})
}

func writeError(w http.ResponseWriter, err error) {
	var ve *domain.ValidationError
	switch {
	case errors.As(err, &ve):
		code := ve.Code
		if code == "" {
			code = "validation_failed"
		}
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, code, "Data tidak valid.", ve.Fields)
	case errors.Is(err, domain.ErrNotFound):
		httpx.Error(w, http.StatusNotFound, "doctor_not_found", "Dokter tidak ditemukan.")
	case errors.Is(err, service.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Anda tidak memiliki akses.")
	default:
		slog.Error("directory request failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal", "Terjadi kesalahan pada server.")
	}
}
