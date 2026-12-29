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
	Prescriptions(ctx context.Context, who authctx.Principal, q service.RxQuery) (service.RxPage, error)
	Prescription(ctx context.Context, who authctx.Principal, id string) (service.RxView, error)
	PrescriptionPDF(ctx context.Context, who authctx.Principal, id string) (pdf.File, error)
	Invoices(ctx context.Context, who authctx.Principal, q service.InvoiceQuery) (service.InvoicePage, error)
	Invoice(ctx context.Context, who authctx.Principal, id string) (service.InvoiceView, error)
	Receipt(ctx context.Context, who authctx.Principal, id string) (pdf.File, error)
	PayInvoice(ctx context.Context, who authctx.Principal, id string) error
	RequestRefill(ctx context.Context, who authctx.Principal, id string, in service.RefillInput) (domain.Refill, error)
	Medications(ctx context.Context, who authctx.Principal, q service.MedicationsQuery) (service.MedicationsView, error)
	SetDoseTaken(ctx context.Context, who authctx.Principal, doseID string, in service.DoseInput) (service.Dose, error)
	SetReminders(ctx context.Context, who authctx.Principal, memberID string, enabled bool, lead int) (domain.Reminder, error)
}

// Handler serves the endpoints.
type Handler struct {
	svc       Views
	verify    httpx.TokenVerifier
	doseLimit *httpx.Limiter
}

// Option customises a Handler.
type Option func(*Handler)

// WithDoseLimiter rate-limits the dose toggle per account.
func WithDoseLimiter(l *httpx.Limiter) Option { return func(h *Handler) { h.doseLimit = l } }

// New returns a Handler.
func New(svc Views, verify httpx.TokenVerifier, opts ...Option) *Handler {
	h := &Handler{svc: svc, verify: verify}
	for _, o := range opts {
		o(h)
	}
	return h
}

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
	route("GET /api/v1/me/prescriptions", h.prescriptions)
	route("GET /api/v1/me/prescriptions/{id}", h.prescription)
	route("GET /api/v1/me/prescriptions/{id}/pdf", h.prescriptionPDF)
	route("POST /api/v1/me/prescriptions/{id}/refill-requests", h.refill)
	route("GET /api/v1/me/invoices", h.invoices)
	route("GET /api/v1/me/invoices/{id}", h.invoice)
	route("GET /api/v1/me/invoices/{id}/receipt", h.receipt)
	route("POST /api/v1/me/invoices/{id}/payments", h.payInvoice)
	route("GET /api/v1/me/medications", h.medications)
	route("PUT /api/v1/me/medications/doses/{doseId}/taken", h.doseTaken)
	route("PUT /api/v1/me/medications/reminders", h.reminders)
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
	case errors.Is(err, domain.ErrPrescriptionNotFound):
		httpx.Error(w, http.StatusNotFound, "prescription_not_found", "Resep tidak ditemukan.")
	case errors.Is(err, domain.ErrInvoiceNotFound):
		httpx.Error(w, http.StatusNotFound, "invoice_not_found", "Tagihan tidak ditemukan.")
	case errors.Is(err, domain.ErrInvoiceNotPaid):
		httpx.Error(w, http.StatusConflict, "invoice_not_paid", "Tagihan ini belum dibayar.")
	case errors.Is(err, domain.ErrNotImplemented):
		httpx.Error(w, http.StatusNotImplemented, "not_implemented", "Pembayaran lewat aplikasi belum tersedia.")
	case errors.Is(err, domain.ErrRefillNotAllowed):
		httpx.Error(w, http.StatusConflict, "refill_not_allowed", "Resep ini tidak dapat diminta ulang dari aplikasi.")
	case errors.Is(err, domain.ErrRefillPending):
		httpx.Error(w, http.StatusConflict, "refill_pending", "Permintaan ulang untuk resep ini masih diproses.")
	case errors.Is(err, domain.ErrDoseNotFound):
		httpx.Error(w, http.StatusNotFound, "dose_not_found", "Jadwal obat tidak ditemukan.")
	case errors.Is(err, domain.ErrDoseOutOfCourse):
		httpx.Error(w, http.StatusConflict, "dose_out_of_course", "Tanggal ini di luar masa pengobatan.")
	case errors.Is(err, domain.ErrPDFNotReady):
		httpx.Error(w, http.StatusConflict, "pdf_not_ready", "PDF belum tersedia untuk hasil ini.")
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Anda tidak memiliki akses.")
	default:
		slog.Error("patientview request failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal", "Terjadi kesalahan pada server.")
	}
}

// --- prescriptions and medicines (#31) ---

func pharmacyBody(p *domain.Pharmacy) any {
	if p == nil {
		return nil
	}
	return map[string]any{"name": p.Name, "address": nullable(p.Address), "open_hours": nil, "phone": nullable(p.Phone)}
}

func rxHead(v service.RxView) map[string]any {
	return map[string]any{"id": v.ID, "code": v.Number, "status": v.Status, "issued_on": v.IssuedOn, "valid_until": v.ValidUntil,
		"doctor": map[string]any{"name": v.DoctorName}, "facility": map[string]any{"id": v.FacilityID, "name": v.FacilityName},
		"pharmacy": pharmacyBody(v.Pharmacy), "family_member_id": v.FamilyMemberID}
}

func (h *Handler) prescriptions(w http.ResponseWriter, r *http.Request) {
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
	page, err := h.svc.Prescriptions(r.Context(), who, service.RxQuery{FamilyMemberID: id, Status: q.Get("status"), Limit: n, Cursor: q.Get("cursor")})
	if err != nil {
		writeError(w, err)
		return
	}
	data := make([]map[string]any, len(page.Rows))
	for i, v := range page.Rows {
		m := rxHead(v)
		m["items_count"] = len(v.Items)
		data[i] = m
	}
	respond(w, map[string]any{"data": data, "next_cursor": nullable(page.Next)})
}

func (h *Handler) prescription(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	v, err := h.svc.Prescription(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	items := make([]map[string]any, len(v.Items))
	for i, it := range v.Items {
		m := map[string]any{"id": it.ID, "drug_name": drugName(it), "dose": it.Dose, "frequency": it.Frequency, "route": nil, "instruction": it.Instruction,
			"as_needed": it.AsNeeded, "duration_days": nil, "quantity": it.Quantity, "is_compound": it.IsCompound}
		if it.DurationDays > 0 {
			m["duration_days"] = it.DurationDays
		}
		if it.IsCompound {
			comps := make([]map[string]any, len(it.Compound))
			for j, c := range it.Compound {
				comps[j] = map[string]any{"name": c.Name, "amount": c.Amount}
			}
			m["components"] = comps
		}
		items[i] = m
	}
	body := rxHead(v)
	body["qr_payload"], body["items"], body["notes_for_patient"] = service.QRPayload(v), items, nil
	respond(w, body)
}

func drugName(it domain.RxItem) string {
	if it.Strength != "" {
		return it.Name + " " + it.Strength
	}
	return it.Name
}

func (h *Handler) prescriptionPDF(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	f, err := h.svc.PrescriptionPDF(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	pdf.Serve(w, f, r.URL.Query().Get("download") == "1")
}

func (h *Handler) refill(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var in struct {
		Note           string `json:"note"`
		PharmacyPickup bool   `json:"pharmacy_pickup"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_json", "Permintaan tidak valid.")
		return
	}
	rf, err := h.svc.RequestRefill(r.Context(), who, r.PathValue("id"), service.RefillInput{Note: in.Note, PharmacyPickup: in.PharmacyPickup})
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, http.StatusCreated, map[string]any{"id": rf.ID, "prescription_id": rf.PrescriptionID, "status": "pending", "created_at": iso(rf.CreatedAt)})
}

func doseBody(d service.Dose) map[string]any {
	return map[string]any{"id": d.ID, "schedule_id": d.ScheduleID, "prescription_item_id": d.ItemID, "name": d.Name, "instruction": d.Instruction, "time": d.Time,
		"as_needed": d.AsNeeded, "taken": d.Taken, "taken_at": isoPtr(d.TakenAt), "course_day": d.CourseDay, "course_days": d.CourseDays}
}

func (h *Handler) medications(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	id, ok := member(w, r)
	if !ok {
		return
	}
	v, err := h.svc.Medications(r.Context(), who, service.MedicationsQuery{FamilyMemberID: id, Date: r.URL.Query().Get("date"), TZ: r.Header.Get("X-Timezone")})
	if err != nil {
		writeError(w, err)
		return
	}
	doses := make([]map[string]any, len(v.Doses))
	for i, d := range v.Doses {
		doses[i] = doseBody(d)
	}
	var active any
	if a := v.ActivePrescrip; a != nil {
		active = map[string]any{"id": a.ID, "code": a.Code, "status": a.Status, "issued_on": a.IssuedOn, "doctor_name": a.DoctorName,
			"pharmacy_name": nullable(a.PharmacyName), "open_hours": nil}
	}
	respond(w, map[string]any{"family_member_id": v.MemberID, "date": v.Date, "doses": doses, "summary": map[string]any{"taken": v.Taken, "total": v.Total},
		"active_prescription": active, "reminders": map[string]any{"enabled": v.Reminder.Enabled, "lead_minutes": v.Reminder.LeadMinutes}})
}

func (h *Handler) doseTaken(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	if limited(w, h.doseLimit, who.UserID) {
		return
	}
	var in struct {
		FamilyMemberID string     `json:"family_member_id"`
		Taken          *bool      `json:"taken"`
		TakenAt        *time.Time `json:"taken_at"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_json", "Permintaan tidak valid.")
		return
	}
	if fields := missing(in.FamilyMemberID, in.Taken == nil, "taken"); fields != nil {
		writeError(w, &domain.ValidationError{Fields: fields})
		return
	}
	d, err := h.svc.SetDoseTaken(r.Context(), who, r.PathValue("doseId"), service.DoseInput{FamilyMemberID: in.FamilyMemberID, Taken: *in.Taken, TakenAt: in.TakenAt})
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, doseBody(d))
}

func (h *Handler) reminders(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var in struct {
		FamilyMemberID string `json:"family_member_id"`
		Enabled        *bool  `json:"enabled"`
		LeadMinutes    *int   `json:"lead_minutes"`
	}
	if err := httpx.DecodeJSON(w, r, &in); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_json", "Permintaan tidak valid.")
		return
	}
	fields := missing(in.FamilyMemberID, false, "")
	if fields == nil {
		fields = map[string]string{}
	}
	if in.Enabled == nil {
		fields["enabled"] = "required"
	}
	if in.LeadMinutes == nil {
		fields["lead_minutes"] = "required"
	}
	if len(fields) > 0 {
		writeError(w, &domain.ValidationError{Fields: fields})
		return
	}
	rem, err := h.svc.SetReminders(r.Context(), who, in.FamilyMemberID, *in.Enabled, *in.LeadMinutes)
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, map[string]any{"enabled": rem.Enabled, "lead_minutes": rem.LeadMinutes})
}

func limited(w http.ResponseWriter, l *httpx.Limiter, key string) bool {
	if l == nil {
		return false
	}
	ok, retry := l.Allow(key)
	if ok {
		return false
	}
	w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
	httpx.Error(w, http.StatusTooManyRequests, "rate_limited", "Terlalu banyak permintaan. Coba lagi nanti.")
	return true
}

// missing reports the required family_member_id (and one more field when absent) as validation fields, or nil.
func missing(memberID string, absent bool, name string) map[string]string {
	f := map[string]string{}
	if memberID == "" {
		f["family_member_id"] = "required"
	}
	if absent {
		f[name] = "required"
	}
	if len(f) == 0 {
		return nil
	}
	return f
}

// --- invoices (#38) ---

func invoiceBody(v service.InvoiceView) map[string]any {
	lines := make([]map[string]any, len(v.Lines))
	for i, l := range v.Lines {
		lines[i] = map[string]any{"description": l.Description, "amount": l.Amount, "covered": l.Covered}
	}
	return map[string]any{"id": v.ID, "number": v.Number, "family_member_id": v.FamilyMemberID, "facility": map[string]any{"id": v.FacilityID, "name": v.FacilityName},
		"issued_on": v.IssuedOn, "status": v.Status, "currency": "IDR", "total": v.Total, "paid": v.Paid, "payer": v.Payer, "lines": lines}
}

func (h *Handler) invoices(w http.ResponseWriter, r *http.Request) {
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
	page, err := h.svc.Invoices(r.Context(), who, service.InvoiceQuery{FamilyMemberID: id, Status: q.Get("status"), Limit: n, Cursor: q.Get("cursor")})
	if err != nil {
		writeError(w, err)
		return
	}
	data := make([]map[string]any, len(page.Rows))
	for i, v := range page.Rows {
		data[i] = invoiceBody(v)
	}
	respond(w, map[string]any{"data": data, "next_cursor": nullable(page.Next)})
}

func (h *Handler) invoice(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	v, err := h.svc.Invoice(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	m := invoiceBody(v)
	pays := []map[string]any{}
	if v.Payment != nil {
		pays = append(pays, map[string]any{"id": v.Payment.ID, "method": v.Payment.Method, "amount": v.Payment.Amount, "paid_at": iso(v.Payment.PaidAt)})
	}
	m["payments"] = pays
	respond(w, m)
}

func (h *Handler) receipt(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	f, err := h.svc.Receipt(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	pdf.Serve(w, f, r.URL.Query().Get("download") == "1")
}

func (h *Handler) payInvoice(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	if err := h.svc.PayInvoice(r.Context(), who, r.PathValue("id")); err != nil {
		writeError(w, err)
	}
}
