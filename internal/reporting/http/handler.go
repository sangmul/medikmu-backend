// Package http serves the compliance report endpoints of the web app.
package http

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/reporting/domain"
	"github.com/sangmul/medikmu-backend/internal/reporting/service"
)

// Reporting is the subset of the service the HTTP layer needs.
type Reporting interface {
	Readiness(ctx context.Context, who authctx.Principal, limit int, cursor string) (domain.Readiness, error)
	FHIR(ctx context.Context, who authctx.Principal, from, to string) (map[string]any, int, error)
	FHIRImmunizations(ctx context.Context, who authctx.Principal, from, to string) (map[string]any, int, error)
	Visits(ctx context.Context, who authctx.Principal, month string) (service.VisitReport, error)
	Evidence(ctx context.Context, who authctx.Principal) (domain.Evidence, error)
}

// Handler serves the endpoints.
type Handler struct {
	svc    Reporting
	verify httpx.TokenVerifier
}

// New returns a Handler.
func New(svc Reporting, verify httpx.TokenVerifier) *Handler {
	return &Handler{svc: svc, verify: verify}
}

// Mount registers the routes.
func (h *Handler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	mux.Handle("GET /api/v1/compliance/satusehat/readiness", auth(http.HandlerFunc(h.readiness)))
	mux.Handle("GET /api/v1/compliance/satusehat/fhir-bundle", auth(http.HandlerFunc(h.fhir)))
	mux.Handle("GET /api/v1/compliance/satusehat/fhir-immunizations", auth(http.HandlerFunc(h.fhirImmunizations)))
	mux.Handle("GET /api/v1/compliance/reports/visits", auth(http.HandlerFunc(h.visits)))
	mux.Handle("GET /api/v1/compliance/reports/evidence", auth(http.HandlerFunc(h.evidence)))
}

func respond(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, status, v)
}

func (h *Handler) readiness(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	limit := 0
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			writeError(w, r, &domain.ValidationError{Fields: map[string]string{"limit": "must be a number"}})
			return
		}
		limit = n
	}
	res, err := h.svc.Readiness(r.Context(), a, limit, r.URL.Query().Get("cursor"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	missing := make([]map[string]any, len(res.Missing))
	for i, m := range res.Missing {
		missing[i] = map[string]any{"patient_id": m.PatientID, "name": m.Name, "age_years": m.AgeYears}
	}
	var next any
	if res.Next != "" {
		next = res.Next
	}
	respond(w, http.StatusOK, map[string]any{"total": res.Total, "with_nik": res.WithNIK, "babies_without_nik": res.BabiesWithoutNIK, "missing_count": res.MissingCount,
		"missing": missing, "next_cursor": next})
}

func (h *Handler) fhir(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	q := r.URL.Query()
	bundle, skipped, err := h.svc.FHIR(r.Context(), a, q.Get("from"), q.Get("to"))
	h.bundle(w, r, bundle, skipped, err)
}

func (h *Handler) fhirImmunizations(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	q := r.URL.Query()
	bundle, skipped, err := h.svc.FHIRImmunizations(r.Context(), a, q.Get("from"), q.Get("to"))
	h.bundle(w, r, bundle, skipped, err)
}

// bundle writes a FHIR bundle: no-store, with the number of patients left out for lack of a NIK.
func (h *Handler) bundle(w http.ResponseWriter, r *http.Request, bundle map[string]any, skipped int, err error) {
	if err != nil {
		writeError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/fhir+json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Skipped-Patients", strconv.Itoa(skipped))
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(bundle); err != nil {
		slog.Error("fhir bundle write failed", "error", err)
	}
}

// csvCell neutralises a cell a spreadsheet would read as a formula.
func csvCell(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

func (h *Handler) visits(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	q := r.URL.Query()
	format := q.Get("format")
	if format != "" && format != "json" && format != "csv" {
		writeError(w, r, &domain.ValidationError{Fields: map[string]string{"format": "must be json or csv"}})
		return
	}
	rep, err := h.svc.Visits(r.Context(), a, q.Get("month"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	if format == "csv" {
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="visits-`+rep.Month+`.csv"`)
		w.Header().Set("Cache-Control", "no-store")
		cw := csv.NewWriter(w)
		_ = cw.Write([]string{"Month", "Doctor", "Payer", "Visits"})
		for _, row := range rep.Rows {
			_ = cw.Write([]string{rep.Month, csvCell(row.Doctor), row.Payer, strconv.Itoa(row.Visits)})
		}
		_ = cw.Write([]string{rep.Month, "Total", "", strconv.Itoa(rep.Total)})
		cw.Flush()
		return
	}
	rows := make([]map[string]any, len(rep.Rows))
	for i, row := range rep.Rows {
		rows[i] = map[string]any{"doctor_id": row.DoctorID, "doctor": row.Doctor, "payer": row.Payer, "visits": row.Visits}
	}
	respond(w, http.StatusOK, map[string]any{"month": rep.Month, "rows": rows, "total": rep.Total})
}

func (h *Handler) evidence(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	e, err := h.svc.Evidence(r.Context(), a)
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusOK, map[string]any{
		"programs": map[string]any{"vaccine_doses": e.VaccineDoses, "family_planning_records": e.FamilyPlanningRecords, "pregnancy_records": e.PregnancyRecords},
		"quality":  map[string]any{"incidents": e.Incidents, "open_incidents": e.OpenIncidents, "hand_hygiene_audits": e.HandHygieneAudits},
		"rme":      map[string]any{"patients_with_nik": e.PatientsWithNIK, "patients": e.Patients}})
}

func writeError(w http.ResponseWriter, r *http.Request, err error) {
	var ve *domain.ValidationError
	switch {
	case errors.As(err, &ve):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", ve.Fields)
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Anda tidak memiliki akses.")
	default:
		slog.Error("reporting request failed", "error", err, "path", r.URL.Path)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Terjadi kesalahan pada server.")
	}
}
