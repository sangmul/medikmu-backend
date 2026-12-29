package recordshttp

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/records/domain"
	"github.com/sangmul/medikmu-backend/internal/records/service"
)

func (h *Handler) mountNotes(mux *http.ServeMux, auth func(http.Handler) http.Handler) {
	mux.Handle("POST /api/v1/patients/{id}/records", auth(http.HandlerFunc(h.createRecord)))
	mux.Handle("GET /api/v1/patients/{id}/records", auth(http.HandlerFunc(h.listRecords)))
	mux.Handle("GET /api/v1/patients/{id}/chart-summary", auth(http.HandlerFunc(h.chartSummary)))
	mux.Handle("GET /api/v1/records/draft-count", auth(http.HandlerFunc(h.draftCount)))
	mux.Handle("GET /api/v1/records/{id}", auth(http.HandlerFunc(h.getRecord)))
	mux.Handle("PATCH /api/v1/records/{id}", auth(http.HandlerFunc(h.patchRecord)))
	mux.Handle("POST /api/v1/records/{id}/sign", auth(http.HandlerFunc(h.signRecord)))
	mux.Handle("POST /api/v1/records/{id}/addenda", auth(http.HandlerFunc(h.addAddendum)))
}

// --- bodies ---

type addendumBody struct {
	ID        string     `json:"id"`
	Text      string     `json:"text"`
	AddedBy   personBody `json:"added_by"`
	CreatedAt string     `json:"created_at"`
}

func toAddendum(a domain.Addendum) addendumBody {
	return addendumBody{ID: a.ID, Text: a.Text, AddedBy: personBody{ID: a.AddedBy.ID, FullName: a.AddedBy.FullName}, CreatedAt: rfc3339(a.CreatedAt)}
}

type recordBody struct {
	ID        string            `json:"id"`
	PatientID string            `json:"patient_id"`
	VisitID   *string           `json:"visit_id"`
	Specialty string            `json:"specialty"`
	Status    string            `json:"status"`
	Version   int               `json:"version"`
	Sections  map[string]string `json:"sections"`
	Doctor    personBody        `json:"doctor"`
	SignedAt  *string           `json:"signed_at"`
	SignedBy  *personBody       `json:"signed_by"`
	Addenda   []addendumBody    `json:"addenda"`
	CreatedAt string            `json:"created_at"`
	UpdatedAt string            `json:"updated_at"`
}

func toRecord(r domain.Record) recordBody {
	b := recordBody{ID: r.ID, PatientID: r.PatientID, VisitID: optional(r.VisitID), Specialty: r.Specialty, Status: r.Status, Version: r.Version,
		Sections: r.Sections, Doctor: personBody{ID: r.Doctor.ID, FullName: r.Doctor.FullName}, Addenda: make([]addendumBody, 0, len(r.Addenda)),
		CreatedAt: rfc3339(r.CreatedAt), UpdatedAt: rfc3339(r.UpdatedAt)}
	if r.SignedAt != nil {
		s := rfc3339(*r.SignedAt)
		b.SignedAt = &s
	}
	if r.SignedBy != nil {
		b.SignedBy = &personBody{ID: r.SignedBy.ID, FullName: r.SignedBy.FullName}
	}
	for _, a := range r.Addenda {
		b.Addenda = append(b.Addenda, toAddendum(a))
	}
	return b
}

type recordViewBody struct {
	recordBody
	Vitals          *vitalsRow      `json:"vitals"`
	Diagnoses       []diagnosisBody `json:"diagnoses"`
	PrescriptionIDs []string        `json:"prescription_ids"`
	LabOrderIDs     []string        `json:"lab_order_ids"`
	SketchIDs       []string        `json:"sketch_ids"`
}

func ids(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

// --- handlers ---

func (h *Handler) createRecord(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		VisitID   string            `json:"visit_id"`
		Specialty string            `json:"specialty"`
		Sections  map[string]string `json:"sections"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return
	}
	rec, err := h.svc.CreateRecord(r.Context(), who, r.PathValue("id"), service.RecordInput{VisitID: req.VisitID, Specialty: req.Specialty, Sections: req.Sections})
	if err != nil {
		writeError(w, r, err)
		return
	}
	w.Header().Set("Location", "/api/v1/records/"+rec.ID)
	writePHI(w, http.StatusCreated, toRecord(rec))
}

func (h *Handler) getRecord(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	v, err := h.svc.GetRecord(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	out := recordViewBody{recordBody: toRecord(v.Record), Diagnoses: make([]diagnosisBody, 0, len(v.Diagnoses)),
		PrescriptionIDs: ids(v.Links.PrescriptionIDs), LabOrderIDs: ids(v.Links.LabOrderIDs), SketchIDs: ids(v.Links.SketchIDs)}
	if v.Vitals != nil {
		row := toRow(*v.Vitals)
		out.Vitals = &row
	}
	for _, d := range v.Diagnoses {
		out.Diagnoses = append(out.Diagnoses, toDiagnosis(d))
	}
	writePHI(w, http.StatusOK, out)
}

func (h *Handler) patchRecord(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Version  int                `json:"version"`
		Sections map[string]*string `json:"sections"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return
	}
	rec, err := h.svc.PatchRecord(r.Context(), who, r.PathValue("id"), req.Version, req.Sections)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePHI(w, http.StatusOK, toRecord(rec))
}

func (h *Handler) signRecord(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Version       int   `json:"version"`
		CompleteVisit *bool `json:"complete_visit"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return
	}
	complete := req.CompleteVisit == nil || *req.CompleteVisit
	rec, err := h.svc.SignRecord(r.Context(), who, r.PathValue("id"), req.Version, complete)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePHI(w, http.StatusOK, toRecord(rec))
}

func (h *Handler) addAddendum(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Text string `json:"text"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
		return
	}
	a, err := h.svc.AddAddendum(r.Context(), who, r.PathValue("id"), req.Text)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePHI(w, http.StatusCreated, toAddendum(a))
}

type recordItem struct {
	ID               string      `json:"id"`
	VisitID          *string     `json:"visit_id"`
	Date             string      `json:"date"`
	Specialty        string      `json:"specialty"`
	Status           string      `json:"status"`
	Title            string      `json:"title"`
	Subtitle         string      `json:"subtitle"`
	Doctor           personBody  `json:"doctor"`
	PrimaryDiagnosis *diagnosisT `json:"primary_diagnosis"`
}

type diagnosisT struct {
	Code  string `json:"code"`
	Title string `json:"title"`
}

func toItem(r domain.RecordSummary) recordItem {
	it := recordItem{ID: r.ID, VisitID: optional(r.VisitID), Date: r.Date, Specialty: r.Specialty, Status: r.Status, Title: r.Title,
		Subtitle: r.Doctor.FullName, Doctor: personBody{ID: r.Doctor.ID, FullName: r.Doctor.FullName}}
	if r.PrimaryDiagnosis != nil {
		it.PrimaryDiagnosis = &diagnosisT{Code: r.PrimaryDiagnosis.Code, Title: r.PrimaryDiagnosis.Title}
	}
	return it
}

func (h *Handler) listRecords(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	limit, cursor, ok := paging(w, q.Get("limit"), q.Get("cursor"))
	if !ok {
		return
	}
	res, err := h.svc.PatientRecords(r.Context(), who, r.PathValue("id"), service.RecordQuery{From: q.Get("from"), To: q.Get("to"), Status: q.Get("status"), Limit: limit, Cursor: cursor})
	if err != nil {
		writeError(w, r, err)
		return
	}
	out := page[recordItem]{Data: make([]recordItem, 0, len(res.Rows))}
	for _, row := range res.Rows {
		out.Data = append(out.Data, toItem(row))
	}
	out.NextCursor = nextCursor(res.Next)
	writePHI(w, http.StatusOK, out)
}

func (h *Handler) draftCount(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	c, err := h.svc.DraftCount(r.Context(), who)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writePHI(w, http.StatusOK, map[string]int{"drafts": c.Drafts, "older_than_today": c.OlderThanToday})
}

type chartBody struct {
	Patient         chartPatient    `json:"patient"`
	Alerts          []chartAlert    `json:"alerts"`
	OpenVisit       *chartOpenVisit `json:"open_visit"`
	LatestVitals    *chartVitals    `json:"latest_vitals"`
	ActiveDiagnoses []chartDx       `json:"active_diagnoses"`
	CurrentMeds     []chartMedicine `json:"current_medicines"`
	RecentVisits    []chartVisit    `json:"recent_visits"`
	RecentLabs      []chartLab      `json:"recent_lab_results"`
	PendingLabs     int             `json:"pending_lab_results"`
	Immunizations   any             `json:"immunizations"`
}

type chartPatient struct {
	ID           string   `json:"id"`
	MRN          string   `json:"mrn"`
	FullName     string   `json:"full_name"`
	Sex          string   `json:"sex"`
	BirthDate    string   `json:"birth_date"`
	GuardianName *string  `json:"guardian_name"`
	Phone        string   `json:"phone"`
	PaymentType  string   `json:"payment_type"`
	BPJSNumber   *string  `json:"bpjs_number"`
	Allergies    []string `json:"allergies"`
}

type chartMedicine struct {
	Name           string  `json:"name"`
	Strength       *string `json:"strength"`
	Detail         string  `json:"detail"`
	Since          string  `json:"since"`
	EndsOn         *string `json:"ends_on"`
	Badge          string  `json:"badge"`
	PrescriptionID string  `json:"prescription_id"`
}

type chartLab struct {
	ResultID string  `json:"result_id"`
	TestCode string  `json:"test_code"`
	TestName string  `json:"test_name"`
	Date     string  `json:"date"`
	Flag     *string `json:"flag"`
	Reviewed bool    `json:"reviewed"`
}

type chartAlert struct {
	Kind string `json:"kind"`
	Text string `json:"text"`
}

type chartOpenVisit struct {
	VisitID        string `json:"visit_id"`
	Status         string `json:"status"`
	WaitingForLabs int    `json:"waiting_for_labs"`
}

type chartVitals struct {
	Date       string   `json:"date"`
	WeightKg   float64  `json:"weight_kg"`
	HeightCm   *float64 `json:"height_cm"`
	TempC      *float64 `json:"temp_c"`
	HRBpm      *int     `json:"hr_bpm"`
	SpO2Pct    *int     `json:"spo2_pct"`
	BPSys      *int     `json:"bp_sys"`
	BPDia      *int     `json:"bp_dia"`
	MeasuredBy string   `json:"measured_by"`
}

type chartDx struct {
	ID     string `json:"id"`
	Code   string `json:"code"`
	Title  string `json:"title"`
	Status string `json:"status"`
	Since  string `json:"since"`
}

type chartVisit struct {
	RecordID   string `json:"record_id"`
	Date       string `json:"date"`
	Title      string `json:"title"`
	DoctorName string `json:"doctor_name"`
}

func (h *Handler) chartSummary(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	c, err := h.svc.ChartSummary(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, r, err)
		return
	}
	p := c.Patient
	allergies := p.Allergies
	if allergies == nil {
		allergies = []string{}
	}
	out := chartBody{
		Patient: chartPatient{ID: p.ID, MRN: p.MRN, FullName: p.FullName, Sex: p.Sex, BirthDate: p.BirthDate, GuardianName: optional(p.GuardianName),
			Phone: p.Phone, PaymentType: p.PaymentType, BPJSNumber: optional(p.BPJSNumber), Allergies: allergies},
		Alerts: make([]chartAlert, 0, len(c.Alerts)), ActiveDiagnoses: make([]chartDx, 0, len(c.Diagnoses)),
		RecentVisits: make([]chartVisit, 0, len(c.RecentVisits)),
		CurrentMeds:  make([]chartMedicine, 0, len(c.Medicines)),
		RecentLabs:   make([]chartLab, 0, len(c.RecentLabs)), PendingLabs: c.PendingLabs,
	}
	for _, m := range c.Medicines {
		out.CurrentMeds = append(out.CurrentMeds, chartMedicine{Name: m.Name, Strength: optional(m.Strength), Detail: m.Detail, Since: m.Since, EndsOn: optional(m.EndsOn),
			Badge: m.Badge, PrescriptionID: m.PrescriptionID})
	}
	for _, l := range c.RecentLabs {
		out.RecentLabs = append(out.RecentLabs, chartLab{ResultID: l.ResultID, TestCode: l.TestCode, TestName: l.TestName, Date: l.Date, Flag: optional(l.Flag), Reviewed: l.Reviewed})
	}
	for _, a := range c.Alerts {
		out.Alerts = append(out.Alerts, chartAlert{Kind: a.Kind, Text: a.Text})
	}
	if c.OpenVisit != nil {
		out.OpenVisit = &chartOpenVisit{VisitID: c.OpenVisit.VisitID, Status: c.OpenVisit.Status, WaitingForLabs: c.OpenVisit.WaitingForLabs}
	}
	if v := c.LatestVitals; v != nil {
		out.LatestVitals = &chartVitals{Date: v.Date, WeightKg: v.WeightKg, HeightCm: v.HeightCm, TempC: v.TempC, HRBpm: v.HRBpm, SpO2Pct: v.SpO2Pct,
			BPSys: v.BPSys, BPDia: v.BPDia, MeasuredBy: v.MeasuredBy.FullName}
	}
	for _, d := range c.Diagnoses {
		out.ActiveDiagnoses = append(out.ActiveDiagnoses, chartDx{ID: d.ID, Code: d.Code, Title: d.Title, Status: d.Status, Since: d.Since})
	}
	for _, v := range c.RecentVisits {
		out.RecentVisits = append(out.RecentVisits, chartVisit{RecordID: v.ID, Date: v.Date, Title: v.Title, DoctorName: v.Doctor.FullName})
	}
	writePHI(w, http.StatusOK, out)
}

// writeNoteError answers the errors only notes produce and reports whether it did.
func writeNoteError(w http.ResponseWriter, err error) bool {
	var exists *domain.RecordExistsError
	var conflict *domain.VersionConflictError
	switch {
	case errors.As(err, &exists):
		httpx.ErrorDetails(w, http.StatusConflict, "record_exists", "Kunjungan ini sudah memiliki catatan.", map[string]string{"record_id": exists.RecordID})
	case errors.As(err, &conflict):
		httpx.ErrorDetails(w, http.StatusConflict, "version_conflict", "Catatan sudah diubah di tempat lain. Muat ulang sebelum menyimpan.", map[string]string{"current_version": strconv.Itoa(conflict.Current)})
	case errors.Is(err, domain.ErrRecordSigned):
		httpx.Error(w, http.StatusConflict, "record_signed", "Catatan sudah ditandatangani. Gunakan addendum untuk menambahkan keterangan.")
	case errors.Is(err, domain.ErrRecordNotSigned):
		httpx.Error(w, http.StatusConflict, "record_not_signed", "Catatan belum ditandatangani. Ubah draf catatan.")
	case errors.Is(err, domain.ErrNotAuthor):
		httpx.Error(w, http.StatusForbidden, "not_record_author", "Hanya dokter yang menulis catatan ini yang dapat mengubah atau menandatanganinya.")
	case errors.Is(err, domain.ErrRecordEmpty):
		httpx.Error(w, http.StatusUnprocessableEntity, "record_empty", "Isi setidaknya satu bagian catatan sebelum menandatangani.")
	case errors.Is(err, domain.ErrVisitNotCompleted):
		httpx.Error(w, http.StatusConflict, "visit_not_completed", "Catatan sudah ditandatangani, tetapi kunjungan belum dapat diselesaikan. Ulangi tanda tangan untuk mencoba lagi.")
	default:
		return false
	}
	return true
}
