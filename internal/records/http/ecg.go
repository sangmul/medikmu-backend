package recordshttp

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/records/domain"
	"github.com/sangmul/medikmu-backend/internal/records/service"
)

func (h *Handler) mountEcg(mux *http.ServeMux, auth func(http.Handler) http.Handler) {
	mux.Handle("POST /api/v1/patients/{id}/ecg", auth(http.HandlerFunc(h.createEcg)))
	mux.Handle("GET /api/v1/patients/{id}/ecg", auth(http.HandlerFunc(h.listEcg)))
	mux.Handle("GET /api/v1/ecg/{id}", auth(http.HandlerFunc(h.getEcg)))
	mux.Handle("PATCH /api/v1/ecg/{id}", auth(http.HandlerFunc(h.patchEcg)))
	mux.Handle("POST /api/v1/ecg/{id}/review", auth(http.HandlerFunc(h.reviewEcg)))
	mux.Handle("GET /api/v1/patients/{id}/trends", auth(http.HandlerFunc(h.trends)))
	mux.Handle("POST /api/v1/patients/{id}/specialty-data", auth(http.HandlerFunc(h.createSpecialty)))
	mux.Handle("GET /api/v1/patients/{id}/specialty-data", auth(http.HandlerFunc(h.listSpecialty)))
}

// --- ECG ---

type ecgBody struct {
	ID             string      `json:"id"`
	PatientID      string      `json:"patient_id"`
	VisitID        *string     `json:"visit_id"`
	RecordedAt     string      `json:"recorded_at"`
	RateBpm        int         `json:"rate_bpm"`
	PRMs           int         `json:"pr_ms"`
	QRSMs          int         `json:"qrs_ms"`
	QTcMs          int         `json:"qtc_ms"`
	Rhythm         string      `json:"rhythm"`
	InvertedTLeads []string    `json:"inverted_t_leads"`
	Interpretation string      `json:"interpretation"`
	Reviewed       bool        `json:"reviewed"`
	ReviewedBy     *personBody `json:"reviewed_by"`
	ReviewedAt     *string     `json:"reviewed_at"`
	SourceFileURL  *string     `json:"source_file_url"`
	CreatedBy      personBody  `json:"created_by"`
}

func toEcg(v service.EcgView) ecgBody {
	b := ecgBody{ID: v.ID, PatientID: v.PatientID, VisitID: optional(v.VisitID), RecordedAt: rfc3339(v.RecordedAt), RateBpm: v.RateBpm, PRMs: v.PRMs,
		QRSMs: v.QRSMs, QTcMs: v.QTcMs, Rhythm: v.Rhythm, InvertedTLeads: v.InvertedTLeads, Interpretation: v.Interpretation, Reviewed: v.Reviewed(),
		SourceFileURL: optional(v.SourceFileURL), CreatedBy: personBody{ID: v.CreatedBy.ID, FullName: v.CreatedBy.FullName}}
	if b.InvertedTLeads == nil {
		b.InvertedTLeads = []string{}
	}
	if v.ReviewedAt != nil {
		at := rfc3339(*v.ReviewedAt)
		b.ReviewedAt = &at
	}
	if v.ReviewedBy != nil {
		b.ReviewedBy = &personBody{ID: v.ReviewedBy.ID, FullName: v.ReviewedBy.FullName}
	}
	return b
}

func (h *Handler) createEcg(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		VisitID        string     `json:"visit_id"`
		RecordedAt     *time.Time `json:"recorded_at"`
		RateBpm        *float64   `json:"rate_bpm"`
		PRMs           *float64   `json:"pr_ms"`
		QRSMs          *float64   `json:"qrs_ms"`
		QTcMs          *float64   `json:"qtc_ms"`
		Rhythm         string     `json:"rhythm"`
		InvertedTLeads []string   `json:"inverted_t_leads"`
		Interpretation string     `json:"interpretation"`
		SourceFileID   string     `json:"source_file_id"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return
	}
	v, err := h.svc.CreateEcg(r.Context(), who, r.PathValue("id"), domain.EcgInput{VisitID: req.VisitID, RecordedAt: req.RecordedAt, RateBpm: req.RateBpm,
		PRMs: req.PRMs, QRSMs: req.QRSMs, QTcMs: req.QTcMs, Rhythm: req.Rhythm, InvertedTLeads: req.InvertedTLeads, Interpretation: req.Interpretation,
		SourceFileID: req.SourceFileID})
	if err != nil {
		writeError(w, r, err)
		return
	}
	w.Header().Set("Location", "/api/v1/ecg/"+v.ID)
	writePHI(w, http.StatusCreated, toEcg(v))
}

func (h *Handler) listEcg(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	limit, cursor, ok := paging(w, q.Get("limit"), q.Get("cursor"))
	if !ok {
		return
	}
	res, err := h.svc.EcgOfPatient(r.Context(), who, r.PathValue("id"), limit, cursor)
	if err != nil {
		writeError(w, r, err)
		return
	}
	out := page[ecgBody]{Data: make([]ecgBody, 0, len(res.Rows))}
	for _, e := range res.Rows {
		out.Data = append(out.Data, toEcg(e))
	}
	out.NextCursor = nextCursor(res.Next)
	writePHI(w, http.StatusOK, out)
}

func (h *Handler) getEcg(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	v, err := h.svc.GetEcg(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePHI(w, http.StatusOK, toEcg(v))
}

func (h *Handler) patchEcg(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Interpretation *string `json:"interpretation"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return
	}
	v, err := h.svc.UpdateEcg(r.Context(), who, r.PathValue("id"), req.Interpretation)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePHI(w, http.StatusOK, toEcg(v))
}

func (h *Handler) reviewEcg(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct{}
	if err := httpx.DecodeJSON(w, r, &req); err != nil && !errors.Is(err, io.EOF) { // `{}` or no body
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return
	}
	v, err := h.svc.ReviewEcg(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePHI(w, http.StatusOK, toEcg(v))
}

// --- trends ---

type pointBody struct {
	Date  string  `json:"date"`
	Value float64 `json:"value"`
}

type seriesBody struct {
	Name   string      `json:"name"`
	Points []pointBody `json:"points"`
}

type referenceBody struct {
	Label  string  `json:"label"`
	Value  float64 `json:"value"`
	Series string  `json:"series,omitempty"`
}

type trendBody struct {
	Metric    string          `json:"metric"`
	Unit      string          `json:"unit"`
	Reference []referenceBody `json:"reference"`
	Series    []seriesBody    `json:"series"`
}

func (h *Handler) trends(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	limit := 0
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Data tidak valid.", map[string]string{"limit": "must be a number"})
			return
		}
		if n == 0 {
			n = -1
		}
		limit = n
	}
	if q.Get("metric") == "" {
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Data tidak valid.", map[string]string{"metric": "is required"})
		return
	}
	t, err := h.svc.Trend(r.Context(), who, r.PathValue("id"), service.TrendQuery{Metric: q.Get("metric"), From: q.Get("from"), To: q.Get("to"), Limit: limit})
	if err != nil {
		writeError(w, r, err)
		return
	}
	out := trendBody{Metric: t.Metric, Unit: t.Unit, Reference: make([]referenceBody, 0, len(t.Reference)), Series: make([]seriesBody, 0, len(t.Series))}
	for _, ref := range t.Reference {
		out.Reference = append(out.Reference, referenceBody{Label: ref.Label, Value: ref.Value, Series: ref.Series})
	}
	for _, s := range t.Series {
		sb := seriesBody{Name: s.Name, Points: make([]pointBody, 0, len(s.Points))}
		for _, p := range s.Points {
			sb.Points = append(sb.Points, pointBody{Date: p.Date, Value: p.Value})
		}
		out.Series = append(out.Series, sb)
	}
	writePHI(w, http.StatusOK, out)
}

// --- specialty data ---

type specialtyBody struct {
	ID        string          `json:"id"`
	PatientID string          `json:"patient_id"`
	Kind      string          `json:"kind"`
	VisitID   *string         `json:"visit_id"`
	Data      json.RawMessage `json:"data"`
	CreatedBy personBody      `json:"created_by"`
	CreatedAt string          `json:"created_at"`
}

func toSpecialty(e domain.SpecialtyEntry) specialtyBody {
	return specialtyBody{ID: e.ID, PatientID: e.PatientID, Kind: e.Kind, VisitID: optional(e.VisitID), Data: e.Data,
		CreatedBy: personBody{ID: e.CreatedBy.ID, FullName: e.CreatedBy.FullName}, CreatedAt: rfc3339(e.CreatedAt)}
}

func (h *Handler) createSpecialty(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Kind    string          `json:"kind"`
		VisitID string          `json:"visit_id"`
		Data    json.RawMessage `json:"data"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return
	}
	e, err := h.svc.CreateSpecialty(r.Context(), who, r.PathValue("id"), service.SpecialtyInput{Kind: req.Kind, VisitID: req.VisitID, Data: req.Data})
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePHI(w, http.StatusCreated, toSpecialty(e))
}

func (h *Handler) listSpecialty(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	limit, cursor, ok := paging(w, q.Get("limit"), q.Get("cursor"))
	if !ok {
		return
	}
	res, err := h.svc.SpecialtyOfPatient(r.Context(), who, r.PathValue("id"), q.Get("kind"), limit, cursor)
	if err != nil {
		writeError(w, r, err)
		return
	}
	out := page[specialtyBody]{Data: make([]specialtyBody, 0, len(res.Rows))}
	for _, e := range res.Rows {
		out.Data = append(out.Data, toSpecialty(e))
	}
	out.NextCursor = nextCursor(res.Next)
	writePHI(w, http.StatusOK, out)
}

// writeEcgError answers the errors only ECG and trends produce and reports whether it did.
func writeEcgError(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, domain.ErrAlreadyReviewed):
		httpx.Error(w, http.StatusConflict, "already_reviewed", "EKG ini sudah ditinjau.")
	case errors.Is(err, domain.ErrUnknownMetric):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "unknown_metric", "Metrik tidak dikenal.", map[string]string{"metric": "unknown metric"})
	case errors.Is(err, domain.ErrUnitMismatch):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "unit_mismatch", "Hasil laboratorium memakai satuan yang berbeda dan tidak dapat digabung dalam satu grafik.",
			map[string]string{"metric": "results use different units"})
	default:
		return false
	}
	return true
}
