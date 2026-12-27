// Package growthhttp serves the growth endpoints: staff measurements and the patient app's Buku KIA growth screen.
package growthhttp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/sangmul/medikmu-backend/internal/growth/domain"
	"github.com/sangmul/medikmu-backend/internal/growth/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// Growth is the subset of the growth service the HTTP layer needs.
type Growth interface {
	Create(ctx context.Context, actor authctx.Principal, patientID string, in service.Input) (service.Row, error)
	List(ctx context.Context, actor authctx.Principal, patientID string, q service.ListQuery) ([]service.Row, error)
	Void(ctx context.Context, actor authctx.Principal, id, reason string) (service.Row, error)
	Chart(ctx context.Context, actor authctx.Principal, patientID, indicator string) (service.Chart, error)
	Growth(ctx context.Context, actor authctx.Principal, memberID string) (service.Growth, error)
	Measurements(ctx context.Context, actor authctx.Principal, memberID, from, to string) ([]service.Row, error)
	MemberChart(ctx context.Context, actor authctx.Principal, memberID, indicator string) (service.Chart, error)
}

// Handler serves the endpoints.
type Handler struct {
	svc    Growth
	verify httpx.TokenVerifier
}

// New returns a Handler.
func New(svc Growth, verify httpx.TokenVerifier) *Handler { return &Handler{svc: svc, verify: verify} }

// Mount registers the routes. Authorization lives in the service.
func (h *Handler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	route := func(p string, f http.HandlerFunc) { mux.Handle(p, auth(f)) }
	route("POST /api/v1/patients/{patientId}/growth/measurements", h.create)
	route("GET /api/v1/patients/{patientId}/growth/measurements", h.list)
	route("GET /api/v1/patients/{patientId}/growth/chart", h.chart)
	route("POST /api/v1/growth/measurements/{id}/void", h.void)
	route("GET /api/v1/kia/growth", h.kiaGrowth)
	route("GET /api/v1/kia/growth/measurements", h.kiaMeasurements)
	route("GET /api/v1/kia/growth/chart", h.kiaChart)
}

func respond(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, status, v)
}

func categoryBody(c domain.Category) map[string]any {
	var note any
	if c.Note != "" {
		note = c.Note
	}
	return map[string]any{"code": c.Code, "label": c.Label, "tone": c.Tone, "note": note}
}

func resultBody(r domain.Result, withFlag bool) map[string]any {
	m := map[string]any{"indicator": r.Indicator, "label": r.Label, "value": round(r.Value, 2), "unit": r.Unit, "z": round(r.Z, 2), "category": categoryBody(r.Category)}
	if withFlag {
		m["flagged"] = r.Flagged
	}
	return m
}

func round(v float64, places int) float64 {
	var p float64 = 1
	for i := 0; i < places; i++ {
		p *= 10
	}
	if v < 0 {
		return -float64(int64(-v*p+0.5)) / p
	}
	return float64(int64(v*p+0.5)) / p
}

func optFloat(v *float64) any {
	if v == nil {
		return nil
	}
	return *v
}

func rowBody(r service.Row, staff bool) map[string]any {
	results := make([]map[string]any, len(r.Results))
	for i, x := range r.Results {
		results[i] = resultBody(x, staff)
	}
	m := map[string]any{"id": r.ID, "date": r.Date, "age_days": r.AgeDays, "weight_kg": optFloat(r.WeightKg), "length_cm": optFloat(r.LengthCm),
		"head_cm": optFloat(r.HeadCm), "results": results}
	if staff {
		m["patient_id"], m["age_label"], m["lying"], m["by"], m["note"] = r.PatientID, domain.AgeLabel(r.AgeDays), r.Lying, r.By, r.Note
		m["recorded_at"] = r.RecordedAt.UTC().Format(time.RFC3339)
		if r.Void != nil {
			m["voided"] = map[string]any{"at": r.Void.At.UTC().Format(time.RFC3339), "by": r.Void.By, "reason": r.Void.Reason}
		}
	} else {
		m["facility_name"] = r.FacilityName
	}
	return m
}

func (h *Handler) create(w http.ResponseWriter, r *http.Request) {
	actor, _ := authctx.From(r.Context())
	var in struct {
		Date      string   `json:"date"`
		WeightKg  *float64 `json:"weight_kg"`
		LengthCm  *float64 `json:"length_cm"`
		HeadCm    *float64 `json:"head_cm"`
		Lying     bool     `json:"lying"`
		Note      string   `json:"note"`
		Confirmed bool     `json:"confirmed"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_json", "Permintaan tidak valid.")
		return
	}
	row, err := h.svc.Create(r.Context(), actor, r.PathValue("patientId"), service.Input{Date: in.Date, WeightKg: in.WeightKg, LengthCm: in.LengthCm,
		HeadCm: in.HeadCm, Lying: in.Lying, Note: in.Note, Confirmed: in.Confirmed})
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusCreated, rowBody(row, true))
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	actor, _ := authctx.From(r.Context())
	q := r.URL.Query()
	rows, err := h.svc.List(r.Context(), actor, r.PathValue("patientId"), service.ListQuery{From: q.Get("from"), To: q.Get("to"), IncludeVoided: q.Get("include_voided") == "true"})
	if err != nil {
		writeError(w, err)
		return
	}
	data := make([]map[string]any, len(rows))
	for i, x := range rows {
		data[i] = rowBody(x, true)
	}
	respond(w, http.StatusOK, map[string]any{"data": data})
}

func (h *Handler) void(w http.ResponseWriter, r *http.Request) {
	actor, _ := authctx.From(r.Context())
	var in struct {
		Reason string `json:"reason"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_json", "Permintaan tidak valid.")
		return
	}
	row, err := h.svc.Void(r.Context(), actor, r.PathValue("id"), in.Reason)
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusOK, rowBody(row, true))
}

func chartBody(c service.Chart) map[string]any {
	pts := make([]map[string]any, len(c.Points))
	for i, p := range c.Points {
		pts[i] = map[string]any{"date": p.Date, "x": p.X, "value": p.Value, "z": p.Z}
	}
	return map[string]any{"indicator": c.Indicator, "sex": c.Sex, "unit": c.Unit, "x_axis": c.XAxis, "curves": c.Curves, "points": pts,
		"range": map[string]any{"from": c.From, "to": c.To}}
}

func (h *Handler) chart(w http.ResponseWriter, r *http.Request) {
	actor, _ := authctx.From(r.Context())
	c, err := h.svc.Chart(r.Context(), actor, r.PathValue("patientId"), r.URL.Query().Get("indicator"))
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusOK, chartBody(c))
}

func member(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.URL.Query().Get("family_member_id")
	if id == "" {
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", map[string]string{"family_member_id": "wajib diisi"})
		return "", false
	}
	return id, true
}

func (h *Handler) kiaGrowth(w http.ResponseWriter, r *http.Request) {
	actor, _ := authctx.From(r.Context())
	id, ok := member(w, r)
	if !ok {
		return
	}
	g, err := h.svc.Growth(r.Context(), actor, id)
	if err != nil {
		writeError(w, err)
		return
	}
	inds := make([]map[string]any, len(g.Indicators))
	for i, x := range g.Indicators {
		m := resultBody(x.Result, false)
		m["suffix"] = x.Suffix
		m["measured_on"] = x.MeasuredOn
		inds[i] = m
	}
	var measured, next any
	if g.MeasuredOn != nil {
		measured = *g.MeasuredOn
	}
	if n := g.Next; n != nil {
		next = map[string]any{"title": n.Title, "detail": n.Detail, "date": n.Date, "badge_tone": n.BadgeTone}
	}
	body := map[string]any{"family_member_id": g.MemberID, "sex": g.Sex, "birth_date": g.BirthDate, "age_days": g.AgeDays, "age_label": g.AgeLabel,
		"measured_on": measured, "indicators": inds, "next_weighing": next}
	if g.OutOfRange {
		body["age_out_of_range"] = true
	}
	respond(w, http.StatusOK, body)
}

func (h *Handler) kiaMeasurements(w http.ResponseWriter, r *http.Request) {
	actor, _ := authctx.From(r.Context())
	id, ok := member(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	rows, err := h.svc.Measurements(r.Context(), actor, id, q.Get("from"), q.Get("to"))
	if err != nil {
		writeError(w, err)
		return
	}
	data := make([]map[string]any, len(rows))
	for i, x := range rows {
		data[i] = rowBody(x, false)
	}
	respond(w, http.StatusOK, map[string]any{"data": data})
}

func (h *Handler) kiaChart(w http.ResponseWriter, r *http.Request) {
	actor, _ := authctx.From(r.Context())
	id, ok := member(w, r)
	if !ok {
		return
	}
	c, err := h.svc.MemberChart(r.Context(), actor, id, r.URL.Query().Get("indicator"))
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusOK, chartBody(c))
}

func writeError(w http.ResponseWriter, err error) {
	var ve *domain.ValidationError
	var ue *domain.UnlikelyError
	switch {
	case errors.As(err, &ve):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", ve.Fields)
	case errors.As(err, &ue):
		details := make([]map[string]any, len(ue.Results))
		for i, r := range ue.Results {
			details[i] = map[string]any{"indicator": r.Indicator, "z": round(r.Z, 1)}
		}
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "measurement_unlikely",
			fmt.Sprintf("Nilai ini sangat tidak mungkin untuk anak. Ukur ulang, dan centang konfirmasi jika nilainya benar (%d indikator).", len(details)), details)
	case errors.Is(err, domain.ErrPatientNotFound):
		httpx.Error(w, http.StatusNotFound, "patient_not_found", "Pasien tidak ditemukan.")
	case errors.Is(err, domain.ErrMeasurementNotFound):
		httpx.Error(w, http.StatusNotFound, "measurement_not_found", "Pengukuran tidak ditemukan.")
	case errors.Is(err, domain.ErrFamilyMemberNotFound):
		httpx.Error(w, http.StatusNotFound, "family_member_not_found", "Anggota keluarga tidak ditemukan.")
	case errors.Is(err, domain.ErrMeasurementExists):
		httpx.Error(w, http.StatusConflict, "measurement_exists", "Sudah ada pengukuran untuk anak ini pada hari tersebut. Batalkan dulu jika salah.")
	case errors.Is(err, domain.ErrAlreadyVoided):
		httpx.Error(w, http.StatusConflict, "already_voided", "Pengukuran ini sudah dibatalkan.")
	case errors.Is(err, domain.ErrBirthDateMissing):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "birth_date_missing", "Tanggal lahir belum diisi.", nil)
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Anda tidak memiliki akses.")
	default:
		slog.Error("growth request failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal", "Terjadi kesalahan pada server.")
	}
}
