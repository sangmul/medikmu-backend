package inpatienthttp

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/sangmul/medikmu-backend/internal/inpatient/domain"
	"github.com/sangmul/medikmu-backend/internal/inpatient/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/idempotency"
)

// Admissions is the part of the service that serves admissions and charts.
type Admissions interface {
	Admit(ctx ctx, a authctx.Principal, in domain.AdmitInput) (service.AdmissionView, error)
	List(ctx ctx, a authctx.Principal, f domain.ListFilter) (service.Admissions, error)
	Get(ctx ctx, a authctx.Principal, id string) (service.ChartView, error)
	Vitals(ctx ctx, a authctx.Principal, id string, limit int, cursor string) (service.VitalsPage, error)
	Transfer(ctx ctx, a authctx.Principal, id, toBedID, reason string) (service.AdmissionView, error)
	Update(ctx ctx, a authctx.Principal, id string, in service.UpdateInput) (service.AdmissionView, error)
	AddVitals(ctx ctx, a authctx.Principal, id string, in domain.VitalInput) (domain.Vital, error)
	AddNote(ctx ctx, a authctx.Principal, id, text string) (domain.Event, error)
	AddOrder(ctx ctx, a authctx.Principal, id, kind, label, detail string) (domain.Order, error)
	CompleteOrder(ctx ctx, a authctx.Principal, id, orderID, result string) (domain.Order, error)
	StopOrder(ctx ctx, a authctx.Principal, id, orderID string) (domain.Order, error)
	SaveRound(ctx ctx, a authctx.Principal, id string, in domain.RoundInput) (domain.Round, error)
	SignRound(ctx ctx, a authctx.Principal, id string, in domain.RoundInput) (domain.Round, error)
	AddAddendum(ctx ctx, a authctx.Principal, id, roundID, text string) (domain.Addendum, error)
	EatingWalking(ctx ctx, a authctx.Principal, id string, on bool) ([]domain.Criterion, error)
}

// WithAdmissions serves the admission endpoints; idem (optional) stores the Idempotency-Key of POST /inpatient/admissions.
func WithAdmissions(svc Admissions, idem idempotency.Store) Option {
	return func(h *Handler) { h.adm, h.idem = svc, idem }
}

func (h *Handler) mountAdmissions(mux *http.ServeMux, auth func(http.Handler) http.Handler) {
	if h.adm == nil {
		return
	}
	idem := func(next http.Handler) http.Handler { return next }
	if h.idem != nil {
		idem = idempotency.Middleware(h.idem)
	}
	f := func(fn http.HandlerFunc) http.Handler { return auth(fn) }
	mux.Handle("POST /api/v1/inpatient/admissions", auth(idem(http.HandlerFunc(h.admit))))
	mux.Handle("GET /api/v1/inpatient/admissions", f(h.listAdmissions))
	mux.Handle("GET /api/v1/inpatient/admissions/{id}", f(h.getAdmission))
	mux.Handle("PATCH /api/v1/inpatient/admissions/{id}", f(h.patchAdmission))
	mux.Handle("POST /api/v1/inpatient/admissions/{id}/transfer", f(h.transfer))
	mux.Handle("GET /api/v1/inpatient/admissions/{id}/vitals", f(h.listVitals))
	mux.Handle("POST /api/v1/inpatient/admissions/{id}/vitals", f(h.addVitals))
	mux.Handle("POST /api/v1/inpatient/admissions/{id}/notes", f(h.addNote))
	mux.Handle("POST /api/v1/inpatient/admissions/{id}/orders", f(h.addOrder))
	mux.Handle("POST /api/v1/inpatient/admissions/{id}/orders/{order_id}/complete", f(h.completeOrder))
	mux.Handle("POST /api/v1/inpatient/admissions/{id}/orders/{order_id}/stop", f(h.stopOrder))
	mux.Handle("PUT /api/v1/inpatient/admissions/{id}/rounds/today", f(h.saveRound))
	mux.Handle("POST /api/v1/inpatient/admissions/{id}/rounds/today/sign", f(h.signRound))
	mux.Handle("POST /api/v1/inpatient/admissions/{id}/rounds/{round_id}/addenda", f(h.addAddendum))
	mux.Handle("PUT /api/v1/inpatient/admissions/{id}/eating-walking", f(h.eatingWalking))
	h.mountDischarge(mux, auth, idem)
	h.mountMedication(mux, auth, idem)
	h.mountSurgery(mux, auth)
	h.mountReferrals(mux, auth)
}

func ts(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func tsp(t *time.Time) any {
	if t == nil {
		return nil
	}
	return ts(*t)
}

func nz(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func person(id, name string) map[string]any {
	return map[string]any{"user_id": nz(id), "full_name": name}
}

func admissionBody(v service.AdmissionView) map[string]any {
	a := v.Admission
	var bed any
	if a.BedID != "" {
		bed = map[string]any{"id": a.BedID, "name": a.BedName, "ward": a.BedWard}
	}
	moves := make([]map[string]any, len(a.Moves))
	for i, m := range a.Moves {
		moves[i] = map[string]any{"from": m.From, "to": m.To, "reason": m.Reason, "at": ts(m.At), "by": m.By}
	}
	var diag any = a.Diagnosis
	if v.HideClinical {
		diag = nil
	}
	b := map[string]any{
		"id": a.ID, "number": a.Number, "patient_id": nz(a.PatientID), "name": a.Name, "age": a.Age, "sex": a.Sex, "admitted_at": ts(a.AdmittedAt),
		"source": a.Source, "diagnosis": diag, "doctor": person(a.DoctorID, a.DoctorName), "bed": bed, "moves": moves, "status": a.Status,
		"stay_day": v.StayDay, "over_stay": v.OverStay, "near_limit": v.NearLimit, "discharge_today": a.DischargeToday, "eating_walking": a.EatingWalking,
		"sep": nz(a.SEP), "discharged_at": tsp(a.DischargedAt), "discharge_note": nz(a.DischargeNote), "admitted_by": person(a.AdmittedByID, a.AdmittedBy),
	}
	if a.BPJSPackage != nil {
		b["bpjs_package"] = *a.BPJSPackage
	} else {
		b["bpjs_package"] = nil
	}
	if a.Allergies != nil {
		b["allergies"] = a.Allergies
	}
	return b
}

func vitalBody(v domain.Vital) map[string]any {
	return map[string]any{"id": v.ID, "at": ts(v.At), "by": person(v.ByID, v.ByName), "temp": v.Temp, "hr": v.HR, "rr": v.RR, "spo2": v.SpO2,
		"bp_sys": v.BPSys, "bp_dia": v.BPDia, "gcs": v.GCS, "note": nz(v.Note)}
}

func eventBody(e domain.Event) map[string]any {
	return map[string]any{"at": ts(e.At), "by": e.By, "text": e.Text}
}

func orderBody(o domain.Order) map[string]any {
	var done, stopped any
	if o.DoneAt != nil {
		done = map[string]any{"at": ts(*o.DoneAt), "by": o.DoneBy, "result": nz(o.Result)}
	}
	if o.StoppedAt != nil {
		stopped = map[string]any{"at": ts(*o.StoppedAt), "by": o.StoppedBy}
	}
	return map[string]any{"id": o.ID, "kind": o.Kind, "label": o.Label, "detail": nz(o.Detail), "at": ts(o.At), "by": o.By, "done": done, "stopped": stopped}
}

func roundBody(r domain.Round) map[string]any {
	ad := make([]map[string]any, len(r.Addenda))
	for i, a := range r.Addenda {
		ad[i] = map[string]any{"at": ts(a.At), "by": a.By, "text": a.Text}
	}
	return map[string]any{"id": r.ID, "date": r.Date, "day": r.Day, "started_at": ts(r.StartedAt), "by": r.By, "s": r.S, "o": r.O, "a": r.A, "p": r.P,
		"orders": r.Orders, "status": r.Status, "signed_at": tsp(r.SignedAt), "addenda": ad}
}

func criteriaBody(cs []domain.Criterion) []map[string]any {
	out := make([]map[string]any, len(cs))
	for i, c := range cs {
		out[i] = map[string]any{"id": c.ID, "label": c.Label, "met": c.Met, "note": c.Note, "manual": c.Manual}
	}
	return out
}

func slice[T any, U any](in []T, f func(T) U) []U {
	out := make([]U, len(in))
	for i, v := range in {
		out[i] = f(v)
	}
	return out
}

func bad(w http.ResponseWriter) {
	httpx.Error(w, http.StatusBadRequest, "invalid_json", "Isi permintaan tidak valid.")
}

func (h *Handler) admit(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		PatientID *string `json:"patient_id"`
		Name      *string `json:"name"`
		Age       *string `json:"age"`
		Sex       *string `json:"sex"`
		Source    string  `json:"source"`
		SourceRef *string `json:"source_ref"`
		Diagnosis string  `json:"diagnosis"`
		DoctorID  string  `json:"doctor_user_id"`
		BedID     string  `json:"bed_id"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		bad(w)
		return
	}
	str := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	v, err := h.adm.Admit(r.Context(), who, domain.AdmitInput{PatientID: str(req.PatientID), Name: str(req.Name), Age: str(req.Age), Sex: str(req.Sex),
		Source: req.Source, SourceRef: str(req.SourceRef), Diagnosis: req.Diagnosis, DoctorID: req.DoctorID, BedID: req.BedID})
	if err != nil {
		writeError(w, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusCreated, admissionBody(v))
}

func (h *Handler) listAdmissions(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	f := domain.ListFilter{Status: q.Get("status"), PatientID: q.Get("patient_id"), Ward: q.Get("ward"), Q: q.Get("q"), Cursor: q.Get("cursor")}
	fields := map[string]string{}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			fields["limit"] = "harus berupa angka"
		}
		f.Limit = n
	}
	loc, err := time.LoadLocation("Asia/Jakarta")
	if err != nil {
		loc = time.FixedZone("WIB", 7*3600)
	}
	for key, dst := range map[string]**time.Time{"from": &f.From, "to": &f.To} {
		if v := q.Get(key); v != "" {
			d, err := time.ParseInLocation("2006-01-02", v, loc)
			if err != nil {
				fields[key] = "format YYYY-MM-DD"
				continue
			}
			if key == "to" {
				d = d.AddDate(0, 0, 1) // inclusive date: the range ends at the next midnight
			}
			*dst = &d
		}
	}
	if len(fields) > 0 {
		writeError(w, &domain.ValidationError{Fields: fields})
		return
	}
	page, err := h.adm.List(r.Context(), who, f)
	if err != nil {
		writeError(w, err)
		return
	}
	var next any
	if page.Next != "" {
		next = page.Next
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{"data": slice(page.Items, admissionBody), "next_cursor": next})
}

func (h *Handler) getAdmission(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	c, err := h.adm.Get(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	b := admissionBody(c.AdmissionView)
	b["vitals"] = slice(c.Vitals, vitalBody)
	b["events"] = slice(c.Events, eventBody)
	b["rounds"] = slice(c.Rounds, roundBody)
	b["orders"] = slice(c.Orders, orderBody)
	b["meds"], b["doses"], b["discharge"] = []any{}, []any{}, nil
	b["criteria"] = criteriaBody(c.Criteria)
	noStore(w)
	httpx.JSON(w, http.StatusOK, b)
}

func (h *Handler) patchAdmission(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		DoctorID  *string         `json:"doctor_user_id"`
		Diagnosis *string         `json:"diagnosis"`
		SEP       json.RawMessage `json:"sep"`
		Package   json.RawMessage `json:"bpjs_package"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		bad(w)
		return
	}
	in := service.UpdateInput{DoctorID: req.DoctorID, Diagnosis: req.Diagnosis}
	if req.SEP != nil {
		in.SEPSet = true
		if !bytes.Equal(req.SEP, []byte("null")) && json.Unmarshal(req.SEP, &in.SEP) != nil {
			bad(w)
			return
		}
	}
	if req.Package != nil {
		in.PackageSet = true
		if !bytes.Equal(req.Package, []byte("null")) && json.Unmarshal(req.Package, &in.BPJSPackage) != nil {
			writeError(w, &domain.ValidationError{Fields: map[string]string{"bpjs_package": "harus berupa bilangan bulat"}})
			return
		}
	}
	v, err := h.adm.Update(r.Context(), who, r.PathValue("id"), in)
	if err != nil {
		writeError(w, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, admissionBody(v))
}

func (h *Handler) transfer(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		ToBedID string `json:"to_bed_id"`
		Reason  string `json:"reason"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		bad(w)
		return
	}
	v, err := h.adm.Transfer(r.Context(), who, r.PathValue("id"), req.ToBedID, req.Reason)
	if err != nil {
		writeError(w, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, admissionBody(v))
}

func (h *Handler) listVitals(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	limit := 0
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			writeError(w, &domain.ValidationError{Fields: map[string]string{"limit": "harus berupa angka"}})
			return
		}
		limit = n
	}
	p, err := h.adm.Vitals(r.Context(), who, r.PathValue("id"), limit, r.URL.Query().Get("cursor"))
	if err != nil {
		writeError(w, err)
		return
	}
	var next any
	if p.Next != "" {
		next = p.Next
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{"data": slice(p.Items, vitalBody), "next_cursor": next})
}

func (h *Handler) addVitals(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Temp  *float64 `json:"temp"`
		HR    *int     `json:"hr"`
		RR    *int     `json:"rr"`
		SpO2  *int     `json:"spo2"`
		BPSys *int     `json:"bp_sys"`
		BPDia *int     `json:"bp_dia"`
		GCS   *int     `json:"gcs"`
		Note  *string  `json:"note"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		bad(w)
		return
	}
	in := domain.VitalInput{Temp: req.Temp, HR: req.HR, RR: req.RR, SpO2: req.SpO2, BPSys: req.BPSys, BPDia: req.BPDia, GCS: req.GCS}
	if req.Note != nil {
		in.Note = *req.Note
	}
	v, err := h.adm.AddVitals(r.Context(), who, r.PathValue("id"), in)
	if err != nil {
		writeError(w, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, vitalBody(v))
}

func (h *Handler) addNote(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Text string `json:"text"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		bad(w)
		return
	}
	e, err := h.adm.AddNote(r.Context(), who, r.PathValue("id"), req.Text)
	if err != nil {
		writeError(w, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, eventBody(e))
}

func (h *Handler) addOrder(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Kind   string  `json:"kind"`
		Label  string  `json:"label"`
		Detail *string `json:"detail"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		bad(w)
		return
	}
	detail := ""
	if req.Detail != nil {
		detail = *req.Detail
	}
	o, err := h.adm.AddOrder(r.Context(), who, r.PathValue("id"), req.Kind, req.Label, detail)
	if err != nil {
		writeError(w, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, orderBody(o))
}

func (h *Handler) completeOrder(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Result *string `json:"result"`
	}
	if r.ContentLength != 0 {
		if err := httpx.DecodeJSON(w, r, &req); err != nil {
			bad(w)
			return
		}
	}
	result := ""
	if req.Result != nil {
		result = *req.Result
	}
	o, err := h.adm.CompleteOrder(r.Context(), who, r.PathValue("id"), r.PathValue("order_id"), result)
	if err != nil {
		writeError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, orderBody(o))
}

func (h *Handler) stopOrder(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	o, err := h.adm.StopOrder(r.Context(), who, r.PathValue("id"), r.PathValue("order_id"))
	if err != nil {
		writeError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, orderBody(o))
}

func roundInput(w http.ResponseWriter, r *http.Request) (domain.RoundInput, bool) {
	var req struct {
		S      string   `json:"s"`
		O      string   `json:"o"`
		A      string   `json:"a"`
		P      string   `json:"p"`
		Orders []string `json:"orders"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		bad(w)
		return domain.RoundInput{}, false
	}
	return domain.RoundInput{S: req.S, O: req.O, A: req.A, P: req.P, Orders: req.Orders}, true
}

func (h *Handler) saveRound(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	in, ok := roundInput(w, r)
	if !ok {
		return
	}
	x, err := h.adm.SaveRound(r.Context(), who, r.PathValue("id"), in)
	if err != nil {
		writeError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, roundBody(x))
}

func (h *Handler) signRound(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	in, ok := roundInput(w, r)
	if !ok {
		return
	}
	x, err := h.adm.SignRound(r.Context(), who, r.PathValue("id"), in)
	if err != nil {
		writeError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, roundBody(x))
}

func (h *Handler) addAddendum(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Text string `json:"text"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		bad(w)
		return
	}
	a, err := h.adm.AddAddendum(r.Context(), who, r.PathValue("id"), r.PathValue("round_id"), req.Text)
	if err != nil {
		writeError(w, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, map[string]any{"at": ts(a.At), "by": a.By, "text": a.Text})
}

func (h *Handler) eatingWalking(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		On *bool `json:"on"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil || req.On == nil {
		bad(w)
		return
	}
	cs, err := h.adm.EatingWalking(r.Context(), who, r.PathValue("id"), *req.On)
	if err != nil {
		writeError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"eating_walking": *req.On, "criteria": criteriaBody(cs)})
}
