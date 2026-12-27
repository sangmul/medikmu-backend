// Package immunizationhttp serves the immunization endpoints: the schedule, staff recording and the patient app's vaccines screen.
package immunizationhttp

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/sangmul/medikmu-backend/internal/immunization/domain"
	"github.com/sangmul/medikmu-backend/internal/immunization/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/pdf"
)

// Immunizations is the subset of the service the HTTP layer needs.
type Immunizations interface {
	Record(ctx context.Context, actor authctx.Principal, patientID string, in service.Input) (domain.Record, error)
	List(ctx context.Context, actor authctx.Principal, patientID string, includeVoided bool) (service.Overview, error)
	Void(ctx context.Context, actor authctx.Principal, id, reason string) (domain.Record, error)
	Reaction(ctx context.Context, actor authctx.Principal, id string, re domain.Reaction) (domain.Record, error)
	Immunizations(ctx context.Context, actor authctx.Principal, memberID string) (service.MemberOverview, error)
	Due(ctx context.Context, actor authctx.Principal, memberID string) ([]service.DueItem, error)
	Card(ctx context.Context, actor authctx.Principal, memberID string) (pdf.File, error)
	DueList(ctx context.Context, actor authctx.Principal, q service.DueQuery) (service.DuePage, error)
	ExportRegister(ctx context.Context, actor authctx.Principal, from, to string) ([]byte, error)
	Coverage(ctx context.Context, actor authctx.Principal, from, to string) (service.Coverage, error)
	CoverageCSV(ctx context.Context, actor authctx.Principal, from, to string) ([]byte, error)
	ExportKIPI(ctx context.Context, actor authctx.Principal, from, to string) ([]byte, error)
}

// Handler serves the endpoints.
type Handler struct {
	svc    Immunizations
	verify httpx.TokenVerifier
}

// New returns a Handler.
func New(svc Immunizations, verify httpx.TokenVerifier) *Handler {
	return &Handler{svc: svc, verify: verify}
}

// Mount registers the routes. Authorization lives in the service.
func (h *Handler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	route := func(p string, f http.HandlerFunc) { mux.Handle(p, auth(f)) }
	route("GET /api/v1/immunizations/schedule", h.schedule)
	route("GET /api/v1/immunizations/due", h.dueList)
	route("GET /api/v1/reports/immunization-register.csv", h.exportRegister)
	route("GET /api/v1/reports/immunization-coverage", h.coverage)
	route("GET /api/v1/reports/immunization-coverage.csv", h.coverageCSV)
	route("GET /api/v1/reports/kipi.csv", h.exportKIPI)
	route("GET /api/v1/patients/{patientId}/immunizations", h.list)
	route("POST /api/v1/patients/{patientId}/immunizations", h.record)
	route("POST /api/v1/immunizations/{id}/void", h.void)
	route("POST /api/v1/immunizations/{id}/reaction", h.reaction)
	route("GET /api/v1/kia/immunizations", h.kia)
	route("GET /api/v1/kia/immunizations/due", h.due)
	route("GET /api/v1/kia/immunizations/card", h.card)
}

func respond(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, status, v)
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (h *Handler) schedule(w http.ResponseWriter, _ *http.Request) {
	data := []map[string]any{}
	for _, d := range domain.Schedule() {
		var after, gap any
		if d.After != "" {
			after, gap = d.After, d.MinGapMonths
		}
		data = append(data, map[string]any{"code": d.Code, "vaccine": d.Vaccine, "dose": d.Dose, "due_months": d.DueMonths, "after": after, "min_gap_months": gap, "protects_against": d.ProtectsAgainst})
	}
	w.Header().Set("Cache-Control", "public, max-age=3600")
	httpx.JSON(w, http.StatusOK, map[string]any{"version": domain.ScheduleVersion, "overdue_after_months": domain.OverdueAfterMonths, "data": data})
}

func recordBody(r domain.Record, patient bool) map[string]any {
	m := map[string]any{"id": r.ID, "date": r.Date, "batch_no": r.BatchNo, "site": r.Site, "vaccinator": r.Vaccinator, "facility_name": r.FacilityName, "reaction": nil}
	if r.Reaction != nil {
		m["reaction"] = map[string]any{"severity": r.Reaction.Severity, "note": r.Reaction.Note}
	}
	if !patient {
		m["code"], m["custom"], m["expiry"], m["consent_id"], m["lot_id"] = r.Code, nullable(r.Custom), r.Expiry, r.ConsentID, nullable(r.LotID)
		m["patient_id"], m["state"] = r.PatientID, "given"
		if r.Void != nil {
			m["voided"] = map[string]any{"at": r.Void.At.UTC().Format(time.RFC3339), "by": r.Void.By, "reason": r.Void.Reason}
		}
	}
	return m
}

func doseBody(d domain.Status, patient bool) map[string]any {
	m := map[string]any{"code": d.Code, "vaccine": d.Vaccine, "dose": d.Dose, "due_months": d.DueMonths, "due_on": d.DueOn, "state": d.State, "protects_against": d.ProtectsAgainst, "record": nil}
	if d.Reason != "" {
		m["reason"] = d.Reason
	}
	if d.Record != nil {
		m["record"] = recordBody(*d.Record, patient)
	}
	return m
}

func summaryBody(s service.Summary) map[string]any {
	return map[string]any{"doses_given": s.Given, "doses_total": s.Total, "overdue_count": s.Overdue, "due_count": s.Due}
}

func customBody(recs []domain.Record) []map[string]any {
	out := []map[string]any{}
	for _, r := range recs {
		out = append(out, map[string]any{"id": r.ID, "name": r.Custom, "date": r.Date, "facility_name": r.FacilityName})
	}
	return out
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	actor, _ := authctx.From(r.Context())
	include := r.URL.Query().Get("include_voided") == "true"
	o, err := h.svc.List(r.Context(), actor, r.PathValue("patientId"), include)
	if err != nil {
		writeError(w, err)
		return
	}
	doses := make([]map[string]any, len(o.Doses))
	for i, d := range o.Doses {
		doses[i] = doseBody(d, false)
	}
	custom := make([]map[string]any, len(o.Custom))
	for i, c := range o.Custom {
		custom[i] = recordBody(c, false)
	}
	voided := make([]map[string]any, len(o.Voided))
	for i, v := range o.Voided {
		voided[i] = recordBody(v, false)
	}
	respond(w, http.StatusOK, map[string]any{"patient_id": o.Subject.ID, "birth_date": o.Subject.BirthDate, "age_months": o.AgeMonths, "summary": summaryBody(sumOf(o.Doses)),
		"doses": doses, "custom_doses": custom, "voided": voided})
}

func sumOf(d []domain.Status) service.Summary {
	var s service.Summary
	s.Total = len(d)
	for _, x := range d {
		switch x.State {
		case domain.StateGiven:
			s.Given++
		case domain.StateOverdue:
			s.Overdue++
		case domain.StateDue:
			s.Due++
		}
	}
	return s
}

func (h *Handler) record(w http.ResponseWriter, r *http.Request) {
	actor, _ := authctx.From(r.Context())
	var in struct {
		Code       string  `json:"code"`
		Custom     *string `json:"custom"`
		Date       string  `json:"date"`
		BatchNo    string  `json:"batch_no"`
		Expiry     string  `json:"expiry"`
		Site       string  `json:"site"`
		Vaccinator string  `json:"vaccinator"`
		ConsentID  string  `json:"consent_id"`
		LotID      *string `json:"lot_id"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_json", "Permintaan tidak valid.")
		return
	}
	si := service.Input{Code: in.Code, Date: in.Date, BatchNo: in.BatchNo, Expiry: in.Expiry, Site: in.Site, Vaccinator: in.Vaccinator, ConsentID: in.ConsentID}
	if in.Custom != nil {
		si.Custom = *in.Custom
	}
	if in.LotID != nil {
		si.LotID = *in.LotID
	}
	rec, err := h.svc.Record(r.Context(), actor, r.PathValue("patientId"), si)
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusCreated, recordBody(rec, false))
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
	rec, err := h.svc.Void(r.Context(), actor, r.PathValue("id"), in.Reason)
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusOK, recordBody(rec, false))
}

func (h *Handler) reaction(w http.ResponseWriter, r *http.Request) {
	actor, _ := authctx.From(r.Context())
	var in struct {
		Severity string `json:"severity"`
		Note     string `json:"note"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_json", "Permintaan tidak valid.")
		return
	}
	rec, err := h.svc.Reaction(r.Context(), actor, r.PathValue("id"), domain.Reaction{Severity: in.Severity, Note: in.Note})
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusOK, recordBody(rec, false))
}

func member(w http.ResponseWriter, r *http.Request, required bool) (string, bool) {
	id := r.URL.Query().Get("family_member_id")
	if id == "" && required {
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", map[string]string{"family_member_id": "wajib diisi"})
		return "", false
	}
	return id, true
}

func (h *Handler) kia(w http.ResponseWriter, r *http.Request) {
	actor, _ := authctx.From(r.Context())
	id, ok := member(w, r, true)
	if !ok {
		return
	}
	o, err := h.svc.Immunizations(r.Context(), actor, id)
	if err != nil {
		writeError(w, err)
		return
	}
	doses := make([]map[string]any, len(o.Doses))
	for i, d := range o.Doses {
		doses[i] = doseBody(d, true)
	}
	respond(w, http.StatusOK, map[string]any{"family_member_id": o.MemberID, "birth_date": o.BirthDate, "age_months": o.AgeMonths, "summary": summaryBody(o.Summary),
		"doses": doses, "custom_doses": customBody(o.Custom)})
}

func (h *Handler) due(w http.ResponseWriter, r *http.Request) {
	actor, _ := authctx.From(r.Context())
	id, _ := member(w, r, false)
	items, err := h.svc.Due(r.Context(), actor, id)
	if err != nil {
		writeError(w, err)
		return
	}
	data := make([]map[string]any, len(items))
	for i, it := range items {
		data[i] = map[string]any{"family_member_id": it.MemberID, "member_name": it.MemberName, "code": it.Code, "vaccine": it.Vaccine, "dose": it.Dose, "state": it.State,
			"due_on": it.DueOn, "protects_against": it.ProtectsAgainst}
	}
	respond(w, http.StatusOK, map[string]any{"data": data})
}

func (h *Handler) dueList(w http.ResponseWriter, r *http.Request) {
	actor, _ := authctx.From(r.Context())
	qs := r.URL.Query()
	q := service.DueQuery{Status: qs.Get("status"), Vaccine: qs.Get("vaccine"), Before: qs.Get("before"), Cursor: qs.Get("cursor")}
	if v := qs.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			writeError(w, &domain.ValidationError{Fields: map[string]string{"limit": "must be 1 to 100"}})
			return
		}
		q.Limit = n
	}
	page, err := h.svc.DueList(r.Context(), actor, q)
	if err != nil {
		writeError(w, err)
		return
	}
	data := make([]map[string]any, len(page.Rows))
	for i, it := range page.Rows {
		data[i] = map[string]any{"patient_id": it.PatientID, "patient_name": it.PatientName, "birth_date": it.BirthDate, "age_months": it.AgeMonths, "code": it.Code,
			"vaccine": it.Vaccine, "dose": it.Dose, "state": it.State, "due_on": it.DueOn, "days_overdue": it.DaysOverdue}
	}
	respond(w, http.StatusOK, map[string]any{"data": data, "next_cursor": nullable(page.Next)})
}

func (h *Handler) exportRegister(w http.ResponseWriter, r *http.Request) {
	actor, _ := authctx.From(r.Context())
	q := r.URL.Query()
	b, err := h.svc.ExportRegister(r.Context(), actor, q.Get("from"), q.Get("to"))
	h.csv(w, "immunization-register.csv", b, err)
}

func (h *Handler) exportKIPI(w http.ResponseWriter, r *http.Request) {
	actor, _ := authctx.From(r.Context())
	q := r.URL.Query()
	b, err := h.svc.ExportKIPI(r.Context(), actor, q.Get("from"), q.Get("to"))
	h.csv(w, "kipi.csv", b, err)
}

func (h *Handler) coverageCSV(w http.ResponseWriter, r *http.Request) {
	actor, _ := authctx.From(r.Context())
	q := r.URL.Query()
	b, err := h.svc.CoverageCSV(r.Context(), actor, q.Get("from"), q.Get("to"))
	h.csv(w, "immunization-coverage.csv", b, err)
}

func (h *Handler) coverage(w http.ResponseWriter, r *http.Request) {
	actor, _ := authctx.From(r.Context())
	q := r.URL.Query()
	c, err := h.svc.Coverage(r.Context(), actor, q.Get("from"), q.Get("to"))
	if err != nil {
		writeError(w, err)
		return
	}
	data := make([]map[string]any, len(c.Rows))
	for i, x := range c.Rows {
		var pct any
		if x.Percent != nil {
			pct = *x.Percent
		}
		data[i] = map[string]any{"code": x.Code, "vaccine": x.Vaccine, "dose": x.Dose, "eligible": x.Eligible, "given": x.Given, "percent": pct}
	}
	respond(w, http.StatusOK, map[string]any{"from": c.From, "to": c.To, "data": data})
}

// csv writes a CSV attachment built by the service with formula-safe cells.
func (h *Handler) csv(w http.ResponseWriter, name string, b []byte, err error) {
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	_, _ = w.Write(b) //nolint:gosec // a CSV attachment built by the service with formula-safe cells
}

func (h *Handler) card(w http.ResponseWriter, r *http.Request) {
	actor, _ := authctx.From(r.Context())
	id, ok := member(w, r, true)
	if !ok {
		return
	}
	f, err := h.svc.Card(r.Context(), actor, id)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	pdf.Serve(w, f, r.URL.Query().Get("download") == "1")
}

func writeError(w http.ResponseWriter, err error) {
	var ve *domain.ValidationError
	var be *domain.BlockedError
	switch {
	case errors.As(err, &ve):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", ve.Fields)
	case errors.As(err, &be):
		httpx.ErrorDetails(w, http.StatusConflict, "dose_blocked", "Dosis ini belum dapat diberikan: "+be.Reason, map[string]string{"reason": be.Reason})
	case errors.Is(err, domain.ErrPatientNotFound):
		httpx.Error(w, http.StatusNotFound, "patient_not_found", "Pasien tidak ditemukan.")
	case errors.Is(err, domain.ErrDoseNotFound):
		httpx.Error(w, http.StatusNotFound, "dose_not_found", "Data imunisasi tidak ditemukan.")
	case errors.Is(err, domain.ErrFamilyMemberNotFound):
		httpx.Error(w, http.StatusNotFound, "family_member_not_found", "Anggota keluarga tidak ditemukan.")
	case errors.Is(err, domain.ErrDoseAlreadyGiven):
		httpx.Error(w, http.StatusConflict, "dose_already_given", "Dosis ini sudah tercatat untuk pasien.")
	case errors.Is(err, domain.ErrAlreadyVoided):
		httpx.Error(w, http.StatusConflict, "already_voided", "Catatan ini sudah dibatalkan.")
	case errors.Is(err, domain.ErrPDFNotReady):
		httpx.Error(w, http.StatusConflict, "pdf_not_ready", "Belum ada imunisasi yang tercatat.")
	case errors.Is(err, domain.ErrVialExpired):
		httpx.Error(w, http.StatusUnprocessableEntity, "vial_expired", "Vial ini sudah kedaluwarsa. Jangan digunakan.")
	case errors.Is(err, domain.ErrDateBeforeBirth):
		httpx.Error(w, http.StatusUnprocessableEntity, "date_before_birth", "Tanggal imunisasi sebelum tanggal lahir.")
	case errors.Is(err, domain.ErrConsentRequired):
		httpx.Error(w, http.StatusUnprocessableEntity, "consent_required", "Persetujuan diperlukan sebelum vaksin diberikan.")
	case errors.Is(err, domain.ErrBirthDateMissing):
		httpx.Error(w, http.StatusUnprocessableEntity, "member_birth_date_missing", "Tanggal lahir belum diisi.")
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Anda tidak memiliki akses.")
	default:
		slog.Error("immunization request failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal", "Terjadi kesalahan pada server.")
	}
}
