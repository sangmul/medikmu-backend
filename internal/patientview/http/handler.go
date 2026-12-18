// Package patientviewhttp exposes the patient app's read-only views of records, vitals and lab results.
package patientviewhttp

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/sangmul/medikmu-backend/internal/patientview/domain"
	"github.com/sangmul/medikmu-backend/internal/patientview/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/pdf"
)

// Views is the subset of the patientview service the HTTP layer needs.
type Views interface {
	Records(ctx context.Context, who authctx.Principal, memberID string) (service.RecordsView, error)
	History(ctx context.Context, who authctx.Principal, q service.HistoryQuery) (service.HistoryPage, error)
	Vitals(ctx context.Context, who authctx.Principal, q service.VitalsQuery) (service.VitalsPage, error)
	LabResults(ctx context.Context, who authctx.Principal, q service.LabQuery) (service.LabPage, error)
	LabResult(ctx context.Context, who authctx.Principal, id string) (service.LabDetail, error)
	LabResultPDF(ctx context.Context, who authctx.Principal, id string) (pdf.File, error)
}

// Handler serves the endpoints.
type Handler struct {
	svc    Views
	verify httpx.TokenVerifier
}

// New returns a Handler.
func New(svc Views, verify httpx.TokenVerifier) *Handler { return &Handler{svc: svc, verify: verify} }

// Mount registers the routes. Every response is `Cache-Control: no-store`; authorization lives in the service.
func (h *Handler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	route := func(pattern string, f http.HandlerFunc) { mux.Handle(pattern, auth(f)) }
	route("GET /api/v1/me/records", h.records)
	route("GET /api/v1/me/records/history", h.history)
	route("GET /api/v1/me/vitals", h.vitals)
	route("GET /api/v1/me/lab-results", h.labResults)
	route("GET /api/v1/me/lab-results/{id}", h.labResult)
	route("GET /api/v1/me/lab-results/{id}/pdf", h.labResultPDF)
}

func respond(w http.ResponseWriter, v any) {
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, http.StatusOK, v)
}

// member reads the required family_member_id. Missing is a 422; the service decides about unknown or foreign ids.
func member(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.URL.Query().Get("family_member_id")
	if id == "" {
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", map[string]string{"family_member_id": "wajib diisi"})
		return "", false
	}
	return id, true
}

// limit reads the optional limit; a malformed one is the 422 of the service (limit 0 means the default).
func limit(w http.ResponseWriter, r *http.Request) (int, bool) {
	v := r.URL.Query().Get("limit")
	if v == "" {
		return 0, true
	}
	n, err := strconv.Atoi(v)
	if err != nil || n == 0 {
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", map[string]string{"limit": "harus berupa angka antara 1 dan 100"})
		return 0, false
	}
	return n, true
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func iso(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func isoPtr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return iso(*t)
}

func (h *Handler) records(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	id, ok := member(w, r)
	if !ok {
		return
	}
	v, err := h.svc.Records(r.Context(), who, id)
	if err != nil {
		writeError(w, err)
		return
	}
	item := func(a service.Allergy) map[string]any {
		return map[string]any{"id": a.ID, "name": a.Name, "detail": "", "severity": nil, "facility_name": a.FacilityName, "recorded_on": nil}
	}
	allergies, conditions := make([]map[string]any, len(v.Allergies)), make([]map[string]any, len(v.Conditions))
	for i, a := range v.Allergies {
		allergies[i] = item(a)
	}
	for i, c := range v.Conditions {
		conditions[i] = item(c)
	}
	var latest any
	if lv := v.LatestVitals; lv != nil {
		m := map[string]any{"measured_on": lv.MeasuredOn, "weight_kg": lv.WeightKg, "weight_delta_kg": nil, "weight_delta_since": nil, "height_cm": nil, "height_note": nil}
		if lv.WeightDeltaKg != nil {
			m["weight_delta_kg"], m["weight_delta_since"] = *lv.WeightDeltaKg, lv.WeightDeltaFrom
		}
		if lv.HeightCm != nil {
			m["height_cm"] = *lv.HeightCm
		}
		latest = m
	}
	docs := make([]map[string]any, len(v.Documents))
	for i, d := range v.Documents {
		docs[i] = map[string]any{"id": d.ID, "kind": d.Kind, "title": d.Title, "subtitle": d.Subtitle, "lab_result_id": nullable(d.LabResultID), "file_id": nil, "date": d.Date}
	}
	links := make([]map[string]any, len(v.Links))
	for i, l := range v.Links {
		links[i] = map[string]any{"facility_id": l.FacilityID, "facility_name": l.FacilityName}
	}
	respond(w, map[string]any{"family_member_id": v.MemberID, "allergies": allergies, "conditions": conditions, "latest_vitals": latest,
		"history": historyBody(v.History), "vaccines": []any{}, "documents": docs, "links": links})
}

func historyBody(items []service.HistoryItem) []map[string]any {
	out := make([]map[string]any, len(items))
	for i, it := range items {
		out[i] = map[string]any{"id": it.ID, "title": it.Title, "summary": "", "date": it.Date, "doctor_name": it.DoctorName, "facility_name": it.FacilityName}
	}
	return out
}

func (h *Handler) history(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	id, ok := member(w, r)
	if !ok {
		return
	}
	n, ok := limit(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	page, err := h.svc.History(r.Context(), who, service.HistoryQuery{FamilyMemberID: id, From: q.Get("from"), To: q.Get("to"), Limit: n, Cursor: q.Get("cursor")})
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, map[string]any{"data": historyBody(page.Items), "next_cursor": nullable(page.Next)})
}

func (h *Handler) vitals(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	id, ok := member(w, r)
	if !ok {
		return
	}
	n, ok := limit(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	page, err := h.svc.Vitals(r.Context(), who, service.VitalsQuery{FamilyMemberID: id, Types: q["type"], From: q.Get("from"), To: q.Get("to"), Limit: n, Cursor: q.Get("cursor")})
	if err != nil {
		writeError(w, err)
		return
	}
	data := make([]map[string]any, len(page.Points))
	for i, p := range page.Points {
		m := map[string]any{"id": p.ID, "type": p.Type, "unit": p.Unit, "measured_at": iso(p.MeasuredAt), "source": "clinic", "facility_name": p.FacilityName}
		if p.Value != nil {
			m["value"] = *p.Value
		}
		if p.Systolic != nil {
			m["systolic"], m["diastolic"] = *p.Systolic, *p.Diastolic
		}
		data[i] = m
	}
	respond(w, map[string]any{"data": data, "next_cursor": nullable(page.Next)})
}

func summaryBody(s service.LabSummary) map[string]any {
	return map[string]any{"id": s.ID, "title": s.Title, "family_member_id": s.FamilyMemberID, "member_name": s.MemberName, "collected_on": s.CollectedOn,
		"laboratory": s.Laboratory, "facility_name": s.FacilityName, "reviewed": s.Reviewed, "is_new": s.IsNew, "abnormal_count": s.AbnormalCount}
}

func (h *Handler) labResults(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	id, ok := member(w, r)
	if !ok {
		return
	}
	n, ok := limit(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	page, err := h.svc.LabResults(r.Context(), who, service.LabQuery{FamilyMemberID: id, Status: q.Get("status"), From: q.Get("from"), To: q.Get("to"), Limit: n, Cursor: q.Get("cursor")})
	if err != nil {
		writeError(w, err)
		return
	}
	data := make([]map[string]any, len(page.Results))
	for i, s := range page.Results {
		data[i] = summaryBody(s)
	}
	respond(w, map[string]any{"data": data, "next_cursor": nullable(page.Next)})
}

func (h *Handler) labResult(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	d, err := h.svc.LabResult(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	items := make([]map[string]any, len(d.Items))
	for i, it := range d.Items {
		items[i] = map[string]any{"code": nullable(it.Code), "name": it.Name, "value": it.Value, "unit": it.Unit, "ref_min": it.RefMin, "ref_max": it.RefMax, "decimals": it.Decimals, "flag": it.Flag}
	}
	body := summaryBody(d.LabSummary)
	body["reported_at"], body["reviewed_at"] = isoPtr(d.ReportedAt), isoPtr(d.ReviewedAt)
	body["meaning"], body["doctor_note"] = d.Meaning, d.DoctorNote
	if d.DoctorName != "" {
		body["doctor"] = map[string]any{"name": d.DoctorName, "avatar_tone": d.DoctorTone}
	} else {
		body["doctor"] = nil
	}
	body["items"], body["pdf_available"] = items, d.PDFAvailable
	respond(w, body)
}

func (h *Handler) labResultPDF(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	f, err := h.svc.LabResultPDF(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	pdf.Serve(w, f, r.URL.Query().Get("download") == "1")
}

func writeError(w http.ResponseWriter, err error) {
	var ve *domain.ValidationError
	switch {
	case errors.As(err, &ve):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", ve.Fields)
	case errors.Is(err, domain.ErrFamilyMemberNotFound):
		httpx.Error(w, http.StatusNotFound, "family_member_not_found", "Anggota keluarga tidak ditemukan.")
	case errors.Is(err, domain.ErrLabResultNotFound):
		httpx.Error(w, http.StatusNotFound, "lab_result_not_found", "Hasil laboratorium tidak ditemukan.")
	case errors.Is(err, domain.ErrLabResultNotReleased):
		httpx.Error(w, http.StatusConflict, "lab_result_not_released", "Hasil ini belum ditinjau dokter.")
	case errors.Is(err, domain.ErrPDFNotReady):
		httpx.Error(w, http.StatusConflict, "pdf_not_ready", "PDF belum tersedia untuk hasil ini.")
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Anda tidak memiliki akses.")
	default:
		slog.Error("patientview request failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal", "Terjadi kesalahan pada server.")
	}
}
