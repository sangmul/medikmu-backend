// Package inpatienthttp serves the inpatient capacity endpoints (#64).
package inpatienthttp

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/sangmul/medikmu-backend/internal/inpatient/domain"
	"github.com/sangmul/medikmu-backend/internal/inpatient/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// Inpatient is the subset of the service the HTTP layer needs.
type Inpatient interface {
	Settings(ctx context.Context, a authctx.Principal) (domain.Settings, error)
	UpdateSettings(ctx context.Context, a authctx.Principal, in domain.SettingsInput) (domain.Settings, error)
	Wards(ctx context.Context, a authctx.Principal) ([]service.Ward, error)
	Beds(ctx context.Context, a authctx.Principal, f domain.BedFilter) ([]service.BedView, error)
	Summary(ctx context.Context, a authctx.Principal) (domain.Counts, error)
	MarkCleaned(ctx context.Context, a authctx.Principal, id string) (service.BedView, error)
	SetOutOfService(ctx context.Context, a authctx.Principal, id string, out bool, reason string) (service.BedView, error)
}

// Handler serves the endpoints.
type Handler struct {
	svc    Inpatient
	verify httpx.TokenVerifier
}

// New returns a Handler.
func New(svc Inpatient, verify httpx.TokenVerifier) *Handler {
	return &Handler{svc: svc, verify: verify}
}

// Mount registers the routes.
func (h *Handler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	mux.Handle("GET /api/v1/inpatient/settings", auth(http.HandlerFunc(h.getSettings)))
	mux.Handle("PUT /api/v1/inpatient/settings", auth(http.HandlerFunc(h.putSettings)))
	mux.Handle("GET /api/v1/inpatient/wards", auth(http.HandlerFunc(h.wards)))
	mux.Handle("GET /api/v1/inpatient/beds", auth(http.HandlerFunc(h.beds)))
	mux.Handle("GET /api/v1/inpatient/bed-board/summary", auth(http.HandlerFunc(h.summary)))
	mux.Handle("POST /api/v1/inpatient/beds/{id}/cleaned", auth(http.HandlerFunc(h.cleaned)))
	mux.Handle("PUT /api/v1/inpatient/beds/{id}/out-of-service", auth(http.HandlerFunc(h.outOfService)))
}

func noStore(w http.ResponseWriter) { w.Header().Set("Cache-Control", "no-store") }

func settingsBody(s domain.Settings) map[string]any {
	var at any
	if s.UpdatedAt != nil {
		at = s.UpdatedAt.UTC().Format(time.RFC3339)
	}
	return map[string]any{
		"facility_id": s.FacilityID, "inpatient_enabled": s.Enabled, "on_duty_doctor_confirmed": s.OnDutyConfirmed, "bed_count": s.BedCount,
		"max_beds": domain.MaxBeds, "max_stay_days": domain.MaxStayDays, "major_surgery_enabled": s.MajorSurgery, "updated_at": at,
	}
}

func bedBody(b service.BedView) map[string]any {
	var reason, adm any
	if b.Reason != "" {
		reason = b.Reason
	}
	if b.Stay != nil {
		adm = map[string]any{
			"id": b.Stay.ID, "number": b.Stay.Number, "patient_name": b.Stay.PatientName, "age": b.Stay.Age, "sex": b.Stay.Sex,
			"diagnosis": b.Stay.Diagnosis, "doctor_name": b.Stay.DoctorName, "stay_day": b.StayDay, "near_limit": b.NearLimit, "over_stay": b.OverStay,
		}
	}
	return map[string]any{"id": b.ID, "name": b.Name, "ward": b.Ward, "status": b.Status, "reason": reason, "admission": adm}
}

func (h *Handler) getSettings(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	s, err := h.svc.Settings(r.Context(), who)
	if err != nil {
		writeError(w, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, settingsBody(s))
}

func (h *Handler) putSettings(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Enabled         *bool `json:"inpatient_enabled"`
		OnDutyConfirmed *bool `json:"on_duty_doctor_confirmed"`
		BedCount        *int  `json:"bed_count"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_json", "Isi permintaan tidak valid.")
		return
	}
	if req.Enabled == nil || req.OnDutyConfirmed == nil || req.BedCount == nil {
		writeError(w, &domain.ValidationError{Fields: map[string]string{"body": "inpatient_enabled, on_duty_doctor_confirmed dan bed_count wajib diisi"}})
		return
	}
	s, err := h.svc.UpdateSettings(r.Context(), who, domain.SettingsInput{Enabled: *req.Enabled, OnDutyConfirmed: *req.OnDutyConfirmed, BedCount: *req.BedCount})
	if err != nil {
		writeError(w, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, settingsBody(s))
}

func (h *Handler) wards(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	ws, err := h.svc.Wards(r.Context(), who)
	if err != nil {
		writeError(w, err)
		return
	}
	items := make([]map[string]any, len(ws))
	for i, x := range ws {
		items[i] = map[string]any{"id": x.ID, "label": x.Label, "bed_count": x.BedCount}
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"data": items})
}

func (h *Handler) beds(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	beds, err := h.svc.Beds(r.Context(), who, domain.BedFilter{Ward: q.Get("ward"), Status: q.Get("status")})
	if err != nil {
		writeError(w, err)
		return
	}
	items := make([]map[string]any, len(beds))
	for i, b := range beds {
		items[i] = bedBody(b)
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{"data": items})
}

func (h *Handler) summary(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	c, err := h.svc.Summary(r.Context(), who)
	if err != nil {
		writeError(w, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{"total": c.Total, "occupied": c.Occupied, "free": c.Free, "cleaning": c.Cleaning,
		"out_of_service": c.OutOfService, "over_stay": c.OverStay, "due_today": c.DueToday, "admitted_today": c.AdmittedToday})
}

func (h *Handler) cleaned(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	b, err := h.svc.MarkCleaned(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, bedBody(b))
}

func (h *Handler) outOfService(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Out    *bool  `json:"out_of_service"`
		Reason string `json:"reason"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil || req.Out == nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_json", "Isi permintaan tidak valid.")
		return
	}
	b, err := h.svc.SetOutOfService(r.Context(), who, r.PathValue("id"), *req.Out, req.Reason)
	if err != nil {
		writeError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, bedBody(b))
}

func writeError(w http.ResponseWriter, err error) {
	var ve *domain.ValidationError
	var biu *domain.BedsInUseError
	switch {
	case errors.As(err, &ve):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", ve.Fields)
	case errors.As(err, &biu):
		httpx.ErrorDetails(w, http.StatusConflict, "beds_in_use", "Tempat tidur masih dipakai, jumlah tidak bisa dikurangi.", map[string]int{"min": biu.Min})
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Anda tidak memiliki akses.")
	case errors.Is(err, domain.ErrNotAvailable):
		httpx.Error(w, http.StatusNotFound, "inpatient_not_available", "Fasilitas ini tidak menyediakan rawat inap.")
	case errors.Is(err, domain.ErrBedNotFound):
		httpx.Error(w, http.StatusNotFound, "bed_not_found", "Tempat tidur tidak ditemukan.")
	case errors.Is(err, domain.ErrBedNotCleaning):
		httpx.Error(w, http.StatusConflict, "bed_not_cleaning", "Tempat tidur tidak sedang dibersihkan.")
	case errors.Is(err, domain.ErrBedOccupied):
		httpx.Error(w, http.StatusConflict, "bed_occupied", "Tempat tidur sedang dipakai pasien.")
	case errors.Is(err, domain.ErrBedNotOutOfSvc):
		httpx.Error(w, http.StatusConflict, "bed_not_out_of_service", "Tempat tidur tidak sedang di luar layanan.")
	default:
		slog.Error("inpatient request failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal", "Terjadi kesalahan pada server.")
	}
}
