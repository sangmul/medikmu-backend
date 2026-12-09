// Package recordshttp exposes the records module over HTTP. Role and facility checks live in the service.
package recordshttp

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/records/domain"
	"github.com/sangmul/medikmu-backend/internal/records/service"
)

// Records is the subset of the records service the HTTP layer needs.
type Records interface {
	PutVitals(ctx context.Context, who authctx.Principal, visitID string, in domain.VitalsInput) (domain.Vitals, bool, error)
	VisitVitals(ctx context.Context, who authctx.Principal, visitID string) (domain.Vitals, error)
	PatientVitals(ctx context.Context, who authctx.Principal, patientID string, q service.VitalsQuery) (service.VitalsPage, error)
	SearchIcd10(ctx context.Context, who authctx.Principal, q, lang string, limit int) ([]domain.Icd10, error)
	GetIcd10(ctx context.Context, who authctx.Principal, code string) (domain.Icd10, error)
	CreateDiagnosis(ctx context.Context, who authctx.Principal, patientID string, in service.DiagnosisInput) (domain.Diagnosis, error)
	ListDiagnoses(ctx context.Context, who authctx.Principal, patientID string, q service.DiagnosisQuery) (service.DiagnosisPage, error)
	UpdateDiagnosis(ctx context.Context, who authctx.Principal, id string, p service.DiagnosisPatch) (domain.Diagnosis, error)
	RemoveDiagnosis(ctx context.Context, who authctx.Principal, id, reason string) error
	CreateRecord(ctx context.Context, who authctx.Principal, patientID string, in service.RecordInput) (domain.Record, error)
	GetRecord(ctx context.Context, who authctx.Principal, id string) (service.RecordView, error)
	PatchRecord(ctx context.Context, who authctx.Principal, id string, version int, sections map[string]*string) (domain.Record, error)
	SignRecord(ctx context.Context, who authctx.Principal, id string, version int, completeVisit bool) (domain.Record, error)
	AddAddendum(ctx context.Context, who authctx.Principal, id, text string) (domain.Addendum, error)
	PatientRecords(ctx context.Context, who authctx.Principal, patientID string, q service.RecordQuery) (service.RecordPage, error)
	DraftCount(ctx context.Context, who authctx.Principal) (domain.DraftCount, error)
	ChartSummary(ctx context.Context, who authctx.Principal, patientID string) (service.Chart, error)
	CreateSketch(ctx context.Context, who authctx.Principal, patientID string, in service.SketchInput) (service.SketchView, error)
	SketchesOfPatient(ctx context.Context, who authctx.Principal, patientID string, q service.SketchQuery) (service.SketchPage, error)
	GetSketch(ctx context.Context, who authctx.Principal, id string) (service.SketchView, error)
	RemoveSketch(ctx context.Context, who authctx.Principal, id string) error
	Odontogram(ctx context.Context, who authctx.Principal, patientID string) (domain.Odontogram, error)
	SaveOdontogram(ctx context.Context, who authctx.Principal, patientID string, in service.OdontogramInput) (domain.Odontogram, error)
	OdontogramRevisions(ctx context.Context, who authctx.Principal, patientID string, limit int, cursor *domain.Cursor) (service.OdontogramPage, error)
	CreateEcg(ctx context.Context, who authctx.Principal, patientID string, in domain.EcgInput) (service.EcgView, error)
	EcgOfPatient(ctx context.Context, who authctx.Principal, patientID string, limit int, cursor *domain.Cursor) (service.EcgPage, error)
	GetEcg(ctx context.Context, who authctx.Principal, id string) (service.EcgView, error)
	UpdateEcg(ctx context.Context, who authctx.Principal, id string, interpretation *string) (service.EcgView, error)
	ReviewEcg(ctx context.Context, who authctx.Principal, id string) (service.EcgView, error)
	Trend(ctx context.Context, who authctx.Principal, patientID string, q service.TrendQuery) (domain.Trend, error)
	CreateSpecialty(ctx context.Context, who authctx.Principal, patientID string, in service.SpecialtyInput) (domain.SpecialtyEntry, error)
	SpecialtyOfPatient(ctx context.Context, who authctx.Principal, patientID, kind string, limit int, cursor *domain.Cursor) (service.SpecialtyPage, error)
}

// Handler serves the records endpoints.
type Handler struct {
	svc    Records
	verify httpx.TokenVerifier
}

// New returns a Handler. verify authenticates access tokens (the auth service's VerifyAccessToken).
func New(svc Records, verify httpx.TokenVerifier) *Handler { return &Handler{svc: svc, verify: verify} }

// Mount registers the records routes.
func (h *Handler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	mux.Handle("PUT /api/v1/visits/{id}/vitals", auth(http.HandlerFunc(h.putVitals)))
	mux.Handle("GET /api/v1/visits/{id}/vitals", auth(http.HandlerFunc(h.getVisitVitals)))
	mux.Handle("GET /api/v1/patients/{id}/vitals", auth(http.HandlerFunc(h.listPatientVitals)))
	mux.Handle("GET /api/v1/icd10", auth(http.HandlerFunc(h.searchIcd10)))
	mux.Handle("GET /api/v1/icd10/{code}", auth(http.HandlerFunc(h.getIcd10)))
	mux.Handle("POST /api/v1/patients/{id}/diagnoses", auth(http.HandlerFunc(h.createDiagnosis)))
	mux.Handle("GET /api/v1/patients/{id}/diagnoses", auth(http.HandlerFunc(h.listDiagnoses)))
	mux.Handle("PATCH /api/v1/diagnoses/{id}", auth(http.HandlerFunc(h.updateDiagnosis)))
	mux.Handle("DELETE /api/v1/diagnoses/{id}", auth(http.HandlerFunc(h.removeDiagnosis)))
	h.mountNotes(mux, auth)
	h.mountSketches(mux, auth)
	h.mountEcg(mux, auth)
}

// --- bodies (mirror api/openapi.yaml) ---

type personBody struct {
	ID       string `json:"id"`
	FullName string `json:"full_name"`
}

type vitalsRow struct {
	VisitID    string     `json:"visit_id"`
	Date       string     `json:"date"`
	WeightKg   float64    `json:"weight_kg"`
	HeightCm   *float64   `json:"height_cm"`
	TempC      *float64   `json:"temp_c"`
	HRBpm      *int       `json:"hr_bpm"`
	SpO2Pct    *int       `json:"spo2_pct"`
	BPSys      *int       `json:"bp_sys"`
	BPDia      *int       `json:"bp_dia"`
	MeasuredAt string     `json:"measured_at"`
	MeasuredBy personBody `json:"measured_by"`
}

type flagsBody struct {
	BP   *string `json:"bp"`
	Temp *string `json:"temp"`
	SpO2 *string `json:"spo2"`
}

type visitVitalsBody struct {
	vitalsRow
	PatientID string    `json:"patient_id"`
	Flags     flagsBody `json:"flags"`
}

func toRow(v domain.Vitals) vitalsRow {
	return vitalsRow{VisitID: v.VisitID, Date: v.Date, WeightKg: v.WeightKg, HeightCm: v.HeightCm, TempC: v.TempC, HRBpm: v.HRBpm,
		SpO2Pct: v.SpO2Pct, BPSys: v.BPSys, BPDia: v.BPDia, MeasuredAt: rfc3339(v.MeasuredAt),
		MeasuredBy: personBody{ID: v.MeasuredBy.ID, FullName: v.MeasuredBy.FullName}}
}

func toVisitVitals(v domain.Vitals) visitVitalsBody {
	f := domain.FlagsFor(v)
	return visitVitalsBody{vitalsRow: toRow(v), PatientID: v.PatientID, Flags: flagsBody{BP: optional(f.BP), Temp: optional(f.Temp), SpO2: optional(f.SpO2)}}
}

type vitalsRequest struct {
	WeightKg *float64 `json:"weight_kg"`
	HeightCm *float64 `json:"height_cm"`
	TempC    *float64 `json:"temp_c"`
	HRBpm    *float64 `json:"hr_bpm"`
	SpO2Pct  *float64 `json:"spo2_pct"`
	BPSys    *float64 `json:"bp_sys"`
	BPDia    *float64 `json:"bp_dia"`
}

type diagnosisBody struct {
	ID            string     `json:"id"`
	PatientID     string     `json:"patient_id"`
	VisitID       *string    `json:"visit_id"`
	Code          string     `json:"code"`
	HasCode       bool       `json:"has_code"`
	Title         string     `json:"title"`
	Kind          string     `json:"kind"`
	Status        string     `json:"status"`
	Note          string     `json:"note"`
	Since         string     `json:"since"`
	ResolvedOn    *string    `json:"resolved_on"`
	AddedBy       personBody `json:"added_by"`
	CreatedAt     string     `json:"created_at"`
	RemovedAt     *string    `json:"removed_at,omitempty"`
	RemovedReason string     `json:"removed_reason,omitempty"`
}

func toDiagnosis(d domain.Diagnosis) diagnosisBody {
	b := diagnosisBody{ID: d.ID, PatientID: d.PatientID, VisitID: optional(d.VisitID), Code: d.Code, HasCode: d.HasCode(), Title: d.Title,
		Kind: d.Kind, Status: d.Status, Note: d.Note, Since: d.Since, ResolvedOn: optional(d.ResolvedOn),
		AddedBy: personBody{ID: d.AddedBy.ID, FullName: d.AddedBy.FullName}, CreatedAt: rfc3339(d.CreatedAt), RemovedReason: d.RemovedReason}
	if d.RemovedAt != nil {
		s := rfc3339(*d.RemovedAt)
		b.RemovedAt = &s
	}
	return b
}

type icd10Body struct {
	Code   string `json:"code"`
	Name   string `json:"name"`
	NameID string `json:"name_id"`
	Group  string `json:"group"`
}

func toIcd10(e domain.Icd10) icd10Body {
	return icd10Body{Code: e.Code, Name: e.Name, NameID: e.NameID, Group: e.Group}
}

type page[T any] struct {
	Data       []T     `json:"data"`
	NextCursor *string `json:"next_cursor"`
}

// --- handlers ---

func (h *Handler) putVitals(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req vitalsRequest
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return
	}
	v, created, err := h.svc.PutVitals(r.Context(), who, r.PathValue("id"), domain.VitalsInput{
		WeightKg: req.WeightKg, HeightCm: req.HeightCm, TempC: req.TempC, HRBpm: req.HRBpm, SpO2Pct: req.SpO2Pct, BPSys: req.BPSys, BPDia: req.BPDia})
	if err != nil {
		writeError(w, r, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writePHI(w, status, toVisitVitals(v))
}

func (h *Handler) getVisitVitals(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	v, err := h.svc.VisitVitals(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePHI(w, http.StatusOK, toVisitVitals(v))
}

func (h *Handler) listPatientVitals(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	limit, cursor, ok := paging(w, q.Get("limit"), q.Get("cursor"))
	if !ok {
		return
	}
	res, err := h.svc.PatientVitals(r.Context(), who, r.PathValue("id"), service.VitalsQuery{From: q.Get("from"), To: q.Get("to"), Limit: limit, Cursor: cursor})
	if err != nil {
		writeError(w, r, err)
		return
	}
	out := page[vitalsRow]{Data: make([]vitalsRow, 0, len(res.Rows))}
	for _, v := range res.Rows {
		out.Data = append(out.Data, toRow(v))
	}
	out.NextCursor = nextCursor(res.Next)
	writePHI(w, http.StatusOK, out)
}

func (h *Handler) searchIcd10(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	limit, _, ok := paging(w, q.Get("limit"), "")
	if !ok {
		return
	}
	hits, err := h.svc.SearchIcd10(r.Context(), who, q.Get("q"), q.Get("lang"), limit)
	if err != nil {
		writeError(w, r, err)
		return
	}
	out := struct {
		Data []icd10Body `json:"data"`
	}{Data: make([]icd10Body, 0, len(hits))}
	for _, e := range hits {
		out.Data = append(out.Data, toIcd10(e))
	}
	w.Header().Set("Cache-Control", "private, max-age=3600") // public reference data
	httpx.JSON(w, http.StatusOK, out)
}

func (h *Handler) getIcd10(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	e, err := h.svc.GetIcd10(r.Context(), who, r.PathValue("code"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "private, max-age=3600")
	httpx.JSON(w, http.StatusOK, toIcd10(e))
}

func (h *Handler) createDiagnosis(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		VisitID string `json:"visit_id"`
		Code    string `json:"code"`
		Title   string `json:"title"`
		Kind    string `json:"kind"`
		Status  string `json:"status"`
		Note    string `json:"note"`
		Since   string `json:"since"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return
	}
	d, err := h.svc.CreateDiagnosis(r.Context(), who, r.PathValue("id"), service.DiagnosisInput{
		VisitID: req.VisitID, Code: req.Code, Title: req.Title, Kind: req.Kind, Status: req.Status, Note: req.Note, Since: req.Since})
	if err != nil {
		writeError(w, r, err)
		return
	}
	w.Header().Set("Location", "/api/v1/diagnoses/"+d.ID)
	writePHI(w, http.StatusCreated, toDiagnosis(d))
}

func (h *Handler) listDiagnoses(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	limit, cursor, ok := paging(w, q.Get("limit"), q.Get("cursor"))
	if !ok {
		return
	}
	include := false
	if v := q.Get("include_removed"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Data tidak valid.", map[string]string{"include_removed": "must be true or false"})
			return
		}
		include = b
	}
	var statuses []string
	for _, s := range strings.Split(q.Get("status"), ",") {
		if s = strings.TrimSpace(s); s != "" {
			statuses = append(statuses, s)
		}
	}
	res, err := h.svc.ListDiagnoses(r.Context(), who, r.PathValue("id"), service.DiagnosisQuery{
		Statuses: statuses, VisitID: q.Get("visit_id"), IncludeRemoved: include, Limit: limit, Cursor: cursor})
	if err != nil {
		writeError(w, r, err)
		return
	}
	out := page[diagnosisBody]{Data: make([]diagnosisBody, 0, len(res.Rows))}
	for _, d := range res.Rows {
		out.Data = append(out.Data, toDiagnosis(d))
	}
	out.NextCursor = nextCursor(res.Next)
	writePHI(w, http.StatusOK, out)
}

func (h *Handler) updateDiagnosis(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Code       *string `json:"code"`
		Title      *string `json:"title"`
		Kind       *string `json:"kind"`
		Status     *string `json:"status"`
		ResolvedOn *string `json:"resolved_on"`
		Note       *string `json:"note"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return
	}
	d, err := h.svc.UpdateDiagnosis(r.Context(), who, r.PathValue("id"), service.DiagnosisPatch{
		Code: req.Code, Title: req.Title, Kind: req.Kind, Status: req.Status, ResolvedOn: req.ResolvedOn, Note: req.Note})
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePHI(w, http.StatusOK, toDiagnosis(d))
}

func (h *Handler) removeDiagnosis(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	if err := h.svc.RemoveDiagnosis(r.Context(), who, r.PathValue("id"), r.URL.Query().Get("reason")); err != nil {
		writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- helpers ---

// writePHI keeps patient data out of shared and browser caches.
func writePHI(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, status, v)
}

func rfc3339(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// paging parses limit and cursor, answering 422 itself on bad input. A zero limit means the default.
func paging(w http.ResponseWriter, limit, cursor string) (int, *domain.Cursor, bool) {
	n := 0
	if limit != "" {
		v, err := strconv.Atoi(limit)
		if err != nil {
			httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Data tidak valid.", map[string]string{"limit": "must be a number"})
			return 0, nil, false
		}
		if v == 0 {
			v = -1 // an explicit 0 is out of range, not "default"
		}
		n = v
	}
	var c *domain.Cursor
	if cursor != "" {
		dc, err := decodeCursor(cursor)
		if err != nil {
			httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Data tidak valid.", map[string]string{"cursor": "malformed"})
			return 0, nil, false
		}
		c = &dc
	}
	return n, c, true
}

func writeError(w http.ResponseWriter, r *http.Request, err error) {
	var ve *domain.ValidationError
	switch {
	case errors.As(err, &ve):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Data tidak valid.", ve.Fields)
	case writeNoteError(w, err): // before the generic cases: ErrVisitNotCompleted wraps a cause such as ErrNotFound
	case writeSketchError(w, err):
	case writeEcgError(w, err):
	case errors.Is(err, domain.ErrUnknownIcd10):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "unknown_icd10", "Kode ICD-10 tidak ada dalam katalog.", map[string]string{"code": "not in the catalog"})
	case errors.Is(err, domain.ErrNotFound):
		httpx.Error(w, http.StatusNotFound, "not_found", "Data tidak ditemukan.")
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Anda tidak memiliki akses.")
	case errors.Is(err, domain.ErrVisitClosed):
		httpx.Error(w, http.StatusConflict, "visit_closed", "Kunjungan sudah selesai atau dibatalkan, tanda vital tidak dapat diubah.")
	case errors.Is(err, domain.ErrVisitNoPatient):
		httpx.Error(w, http.StatusConflict, "visit_no_patient", "Pasien belum terdaftar. Lakukan check-in terlebih dahulu.")
	case errors.Is(err, domain.ErrPrimaryExists):
		httpx.Error(w, http.StatusConflict, "primary_exists", "Kunjungan ini sudah memiliki diagnosis utama.")
	default:
		slog.Error("records request failed", "error", err, "path", r.URL.Path)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Terjadi kesalahan pada server.")
	}
}

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// The cursor is opaque to clients: base64url("<unix nanos>|<id>").
func encodeCursor(c domain.Cursor) string {
	return base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf("%d|%s", c.At.UnixNano(), c.ID)))
}

func nextCursor(c *domain.Cursor) *string {
	if c == nil {
		return nil
	}
	s := encodeCursor(*c)
	return &s
}

func decodeCursor(s string) (domain.Cursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return domain.Cursor{}, err
	}
	nanos, id, ok := strings.Cut(string(raw), "|")
	n, perr := strconv.ParseInt(nanos, 10, 64)
	if !ok || perr != nil || !uuidRe.MatchString(id) {
		return domain.Cursor{}, errors.New("malformed cursor")
	}
	return domain.Cursor{At: time.Unix(0, n).UTC(), ID: id}, nil
}
