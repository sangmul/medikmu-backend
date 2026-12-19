// Package http serves the quality endpoints of the web app: incidents, hand hygiene and medical waste.
package http

import (
	"context"
	"encoding/csv"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/quality/domain"
	"github.com/sangmul/medikmu-backend/internal/quality/service"
)

// Quality is the subset of the service the HTTP layer needs.
type Quality interface {
	Report(ctx context.Context, who authctx.Principal, in service.ReportInput) (domain.Incident, error)
	Incidents(ctx context.Context, who authctx.Principal, q service.IncidentQuery) (service.IncidentList, error)
	StartReview(ctx context.Context, who authctx.Principal, id string) (domain.Incident, error)
	Close(ctx context.Context, who authctx.Principal, id, rootCause, corrective string) (domain.Incident, error)
	AddHygiene(ctx context.Context, who authctx.Principal, in service.HygieneInput) (domain.HandHygieneAudit, error)
	Hygiene(ctx context.Context, who authctx.Principal, q service.HygieneQuery) (service.HygieneList, error)
	LogWaste(ctx context.Context, who authctx.Principal, in service.WasteInput) (domain.WasteEntry, error)
	Waste(ctx context.Context, who authctx.Principal, q service.WasteQuery) (service.WasteList, error)
	HandOver(ctx context.Context, who authctx.Principal, id string, in service.HandOverInput) (domain.WasteEntry, error)
	Today() string
}

// Handler serves the endpoints.
type Handler struct {
	svc    Quality
	verify httpx.TokenVerifier
}

// New returns a Handler.
func New(svc Quality, verify httpx.TokenVerifier) *Handler { return &Handler{svc: svc, verify: verify} }

// Mount registers the routes.
func (h *Handler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	mux.Handle("POST /api/v1/incidents", auth(http.HandlerFunc(h.report)))
	mux.Handle("GET /api/v1/incidents", auth(http.HandlerFunc(h.incidents)))
	mux.Handle("POST /api/v1/incidents/{id}/start-review", auth(http.HandlerFunc(h.startReview)))
	mux.Handle("POST /api/v1/incidents/{id}/close", auth(http.HandlerFunc(h.close)))
	mux.Handle("POST /api/v1/hand-hygiene-audits", auth(http.HandlerFunc(h.addHygiene)))
	mux.Handle("GET /api/v1/hand-hygiene-audits", auth(http.HandlerFunc(h.hygiene)))
	mux.Handle("POST /api/v1/waste-entries", auth(http.HandlerFunc(h.logWaste)))
	mux.Handle("GET /api/v1/waste-entries", auth(http.HandlerFunc(h.waste)))
	mux.Handle("POST /api/v1/waste-entries/{id}/handover", auth(http.HandlerFunc(h.handOver)))
}

func respond(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, status, v)
}

func nilIf(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func ts(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func badBody(w http.ResponseWriter, r *http.Request) {
	writeError(w, r, &domain.ValidationError{Fields: map[string]string{"body": "invalid request"}})
}

// csvCell neutralises a cell a spreadsheet would read as a formula.
func csvCell(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

func writeCSV(w http.ResponseWriter, name string, header []string, rows [][]string) {
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`.csv"`)
	w.Header().Set("Cache-Control", "no-store")
	cw := csv.NewWriter(w)
	_ = cw.Write(header)
	for _, row := range rows {
		out := make([]string, len(row))
		for i, c := range row {
			out[i] = csvCell(c)
		}
		_ = cw.Write(out)
	}
	cw.Flush()
}

func listParams(r *http.Request) (limit int, csvOut bool, err error) {
	q := r.URL.Query()
	if v := q.Get("limit"); v != "" {
		n, e := strconv.Atoi(v)
		if e != nil {
			return 0, false, &domain.ValidationError{Fields: map[string]string{"limit": "must be a number"}}
		}
		limit = n
	}
	switch q.Get("format") {
	case "", "json":
	case "csv":
		csvOut = true
	default:
		return 0, false, &domain.ValidationError{Fields: map[string]string{"format": "must be json or csv"}}
	}
	return limit, csvOut, nil
}

// --- incidents ---

func incidentBody(i domain.Incident, today string) map[string]any {
	var inv, closure any
	if i.InvestigationStartedAt != nil {
		inv = map[string]any{"started_at": ts(*i.InvestigationStartedAt), "by": i.InvestigationBy}
	}
	if i.ClosedAt != nil {
		closure = map[string]any{"at": ts(*i.ClosedAt), "by": i.ClosedBy, "root_cause": i.RootCause, "corrective_action": i.CorrectiveAction}
	}
	return map[string]any{"id": i.ID, "number": i.Number, "date": i.Date, "time": nilIf(i.Time), "reported_at": ts(i.ReportedAt),
		"reported_by": map[string]any{"user_id": nilIf(i.ReportedBy.ID), "name": i.ReportedBy.Name}, "type": i.Type, "category": i.Category, "grade": i.Grade,
		"location": i.Location, "patient_id": nilIf(i.PatientID), "description": i.Description, "immediate_action": i.ImmediateAction, "status": i.Status,
		"review_kind": domain.ReviewKind(i.Grade), "due_date": i.DueDate, "overdue": i.Overdue(today), "investigation": inv, "closure": closure}
}

func (h *Handler) report(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		Date            string  `json:"date"`
		Time            *string `json:"time"`
		Type            string  `json:"type"`
		Category        string  `json:"category"`
		Grade           string  `json:"grade"`
		Location        string  `json:"location"`
		PatientID       *string `json:"patient_id"`
		Description     string  `json:"description"`
		ImmediateAction string  `json:"immediate_action"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		badBody(w, r)
		return
	}
	str := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	inc, err := h.svc.Report(r.Context(), a, service.ReportInput{Date: in.Date, Time: str(in.Time), Type: in.Type, Category: in.Category, Grade: in.Grade, Location: in.Location,
		PatientID: str(in.PatientID), Description: in.Description, ImmediateAction: in.ImmediateAction})
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusCreated, incidentBody(inc, h.svc.Today()))
}

func (h *Handler) incidents(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	limit, csvOut, err := listParams(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	q := r.URL.Query()
	res, err := h.svc.Incidents(r.Context(), a, service.IncidentQuery{Status: q.Get("status"), From: q.Get("from"), To: q.Get("to"), Type: q.Get("type"), Category: q.Get("category"),
		Grade: q.Get("grade"), Query: q.Get("q"), Cursor: q.Get("cursor"), Limit: limit, CSV: csvOut})
	if err != nil {
		writeError(w, r, err)
		return
	}
	if csvOut {
		rows := make([][]string, len(res.Incidents))
		for i, x := range res.Incidents {
			rows[i] = []string{x.Number, x.Date, x.Time, x.Type, x.Category, x.Grade, x.Location, x.PatientName, x.Description, x.ImmediateAction, x.Status, x.DueDate,
				x.RootCause, x.CorrectiveAction, x.ReportedBy.Name}
		}
		writeCSV(w, "incidents", []string{"Number", "Date", "Time", "Type", "Category", "Grade", "Location", "Patient", "Description", "Immediate action", "Status", "Due",
			"Root cause", "Corrective action", "Reported by"}, rows)
		return
	}
	data := make([]map[string]any, len(res.Incidents))
	for i, x := range res.Incidents {
		data[i] = incidentBody(x, res.Today)
	}
	respond(w, http.StatusOK, map[string]any{"data": data, "next_cursor": nilIf(res.Next),
		"counts": map[string]any{"reported": res.Counts.Reported, "investigating": res.Counts.Investigating, "closed": res.Counts.Closed, "overdue": res.Counts.Overdue}})
}

func (h *Handler) startReview(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	inc, err := h.svc.StartReview(r.Context(), a, r.PathValue("id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusOK, incidentBody(inc, h.svc.Today()))
}

func (h *Handler) close(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		RootCause        string `json:"root_cause"`
		CorrectiveAction string `json:"corrective_action"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		badBody(w, r)
		return
	}
	inc, err := h.svc.Close(r.Context(), a, r.PathValue("id"), in.RootCause, in.CorrectiveAction)
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusOK, incidentBody(inc, h.svc.Today()))
}

// --- hand hygiene ---

func hygieneBody(a domain.HandHygieneAudit) map[string]any {
	return map[string]any{"id": a.ID, "date": a.Date, "unit": a.Unit, "observer": a.Observer, "observed": a.Observed, "compliant": a.Compliant,
		"rate": domain.Rate(a.Compliant, a.Observed), "notes": nilIf(a.Notes), "recorded_at": ts(a.RecordedAt)}
}

func (h *Handler) addHygiene(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		Date      string `json:"date"`
		Unit      string `json:"unit"`
		Observer  string `json:"observer"`
		Observed  int    `json:"observed"`
		Compliant int    `json:"compliant"`
		Notes     string `json:"notes"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		badBody(w, r)
		return
	}
	res, err := h.svc.AddHygiene(r.Context(), a, service.HygieneInput{Date: in.Date, Unit: in.Unit, Observer: in.Observer, Observed: in.Observed, Compliant: in.Compliant, Notes: in.Notes})
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusCreated, hygieneBody(res))
}

func (h *Handler) hygiene(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	limit, csvOut, err := listParams(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	q := r.URL.Query()
	res, err := h.svc.Hygiene(r.Context(), a, service.HygieneQuery{From: q.Get("from"), To: q.Get("to"), Unit: q.Get("unit"), Month: q.Get("month"), Cursor: q.Get("cursor"), Limit: limit, CSV: csvOut})
	if err != nil {
		writeError(w, r, err)
		return
	}
	if csvOut {
		rows := make([][]string, len(res.Audits))
		for i, x := range res.Audits {
			rows[i] = []string{x.Date, x.Unit, x.Observer, strconv.Itoa(x.Observed), strconv.Itoa(x.Compliant), strconv.Itoa(domain.Rate(x.Compliant, x.Observed)), x.Notes}
		}
		writeCSV(w, "hand-hygiene", []string{"Date", "Unit", "Observer", "Observed", "Compliant", "Rate", "Notes"}, rows)
		return
	}
	data := make([]map[string]any, len(res.Audits))
	for i, x := range res.Audits {
		data[i] = hygieneBody(x)
	}
	var month any
	if m := res.MonthRate; m != nil {
		var rate any
		if m.Observed > 0 {
			rate = domain.Rate(m.Compliant, m.Observed)
		}
		month = map[string]any{"month": m.Month, "observed": m.Observed, "compliant": m.Compliant, "rate": rate}
	}
	respond(w, http.StatusOK, map[string]any{"data": data, "next_cursor": nilIf(res.Next), "target": domain.HygieneTarget, "month_rate": month})
}

// --- waste ---

func wasteBody(e domain.WasteEntry, today string) map[string]any {
	var handover, storage any
	if e.Handover != nil {
		handover = map[string]any{"date": e.Handover.Date, "transporter": e.Handover.Transporter, "manifest": e.Handover.Manifest, "by": e.Handover.By}
	} else {
		storage = map[string]any{"days": e.StorageDays(today), "max_days": domain.WasteMaxDays[e.Category], "overdue": e.Overdue(today)}
	}
	return map[string]any{"id": e.ID, "date": e.Date, "category": e.Category, "kg": e.KG, "stored_at": e.StoredAt, "recorded_by": e.RecordedBy, "handover": handover, "storage": storage}
}

func (h *Handler) logWaste(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		Date     string  `json:"date"`
		Category string  `json:"category"`
		KG       float64 `json:"kg"`
		StoredAt string  `json:"stored_at"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		badBody(w, r)
		return
	}
	e, err := h.svc.LogWaste(r.Context(), a, service.WasteInput{Date: in.Date, Category: in.Category, KG: in.KG, StoredAt: in.StoredAt})
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusCreated, wasteBody(e, h.svc.Today()))
}

func (h *Handler) waste(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	limit, csvOut, err := listParams(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	q := r.URL.Query()
	res, err := h.svc.Waste(r.Context(), a, service.WasteQuery{Status: q.Get("status"), Category: q.Get("category"), From: q.Get("from"), To: q.Get("to"), Cursor: q.Get("cursor"), Limit: limit, CSV: csvOut})
	if err != nil {
		writeError(w, r, err)
		return
	}
	if csvOut {
		rows := make([][]string, len(res.Entries))
		for i, x := range res.Entries {
			row := []string{x.Date, x.Category, strconv.FormatFloat(x.KG, 'f', 2, 64), x.StoredAt, x.RecordedBy, "", "", ""}
			if x.Handover != nil {
				row[5], row[6], row[7] = x.Handover.Date, x.Handover.Transporter, x.Handover.Manifest
			}
			rows[i] = row
		}
		writeCSV(w, "waste", []string{"Date", "Category", "Kg", "Stored at", "Recorded by", "Handed over", "Transporter", "Manifest"}, rows)
		return
	}
	data := make([]map[string]any, len(res.Entries))
	for i, x := range res.Entries {
		data[i] = wasteBody(x, res.Today)
	}
	respond(w, http.StatusOK, map[string]any{"data": data, "next_cursor": nilIf(res.Next), "stored_kg": res.StoredKG, "overdue_count": res.OverdueCount})
}

func (h *Handler) handOver(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		Date        string `json:"date"`
		Transporter string `json:"transporter"`
		Manifest    string `json:"manifest"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		badBody(w, r)
		return
	}
	e, err := h.svc.HandOver(r.Context(), a, r.PathValue("id"), service.HandOverInput{Date: in.Date, Transporter: in.Transporter, Manifest: in.Manifest})
	if err != nil {
		writeError(w, r, err)
		return
	}
	respond(w, http.StatusOK, wasteBody(e, h.svc.Today()))
}

func writeError(w http.ResponseWriter, r *http.Request, err error) {
	var ve *domain.ValidationError
	switch {
	case errors.As(err, &ve):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", ve.Fields)
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Anda tidak memiliki akses.")
	case errors.Is(err, domain.ErrPatientNotFound):
		httpx.Error(w, http.StatusNotFound, "patient_not_found", "Pasien tidak ditemukan.")
	case errors.Is(err, domain.ErrIncidentNotFound):
		httpx.Error(w, http.StatusNotFound, "incident_not_found", "Laporan insiden tidak ditemukan.")
	case errors.Is(err, domain.ErrEntryNotFound):
		httpx.Error(w, http.StatusNotFound, "entry_not_found", "Catatan limbah tidak ditemukan.")
	case errors.Is(err, domain.ErrReviewAlreadyStarted):
		httpx.Error(w, http.StatusConflict, "review_already_started", "Penelaahan sudah dimulai.")
	case errors.Is(err, domain.ErrReviewNotStarted):
		httpx.Error(w, http.StatusConflict, "review_not_started", "Mulai penelaahan sebelum menutup laporan.")
	case errors.Is(err, domain.ErrAlreadyClosed):
		httpx.Error(w, http.StatusConflict, "already_closed", "Laporan sudah ditutup dan tidak dapat diubah.")
	case errors.Is(err, domain.ErrAlreadyHandedOver):
		httpx.Error(w, http.StatusConflict, "already_handed_over", "Limbah ini sudah diserahkan.")
	default:
		path := ""
		if r != nil {
			path = r.URL.Path
		}
		slog.Error("quality request failed", "error", err, "path", path)
		httpx.Error(w, http.StatusInternalServerError, "internal_error", "Terjadi kesalahan pada server.")
	}
}
