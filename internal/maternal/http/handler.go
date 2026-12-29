// Package maternalhttp serves the maternal-child endpoints: staff booking and visits, and the patient app's Buku KIA screens.
package maternalhttp

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/sangmul/medikmu-backend/internal/maternal/domain"
	"github.com/sangmul/medikmu-backend/internal/maternal/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// Maternal is the subset of the service the HTTP layer needs.
type Maternal interface {
	Book(ctx context.Context, a authctx.Principal, patientID string, in service.BookInput) (domain.Pregnancy, error)
	Pregnancies(ctx context.Context, a authctx.Principal, patientID string) ([]domain.Pregnancy, error)
	Get(ctx context.Context, a authctx.Principal, id string) (service.Detail, error)
	AddVisit(ctx context.Context, a authctx.Principal, id string, in service.VisitInput) (domain.Visit, []domain.Alert, error)
	Close(ctx context.Context, a authctx.Principal, id, status string, o domain.Outcome) (domain.Pregnancy, error)
	AddPostnatal(ctx context.Context, a authctx.Principal, id string, in service.PostnatalInput) (domain.Postnatal, []domain.Alert, error)
	AddNeonatal(ctx context.Context, a authctx.Principal, id string, in service.NeonatalInput) (domain.Neonatal, []domain.Alert, error)
	SaveBirthCare(ctx context.Context, a authctx.Principal, id string, in service.BirthCareInput) (domain.BirthCare, error)
	Due(ctx context.Context, a authctx.Principal) ([]service.DueItem, error)
	ListActive(ctx context.Context, a authctx.Principal, q service.ListQuery) (service.ListPage, error)
	ExportAntenatalRegister(ctx context.Context, a authctx.Principal, from, to string) ([]byte, error)
	Today() string

	Antenatal(ctx context.Context, a authctx.Principal, memberID string) (*service.PregnancyView, error)
	AntenatalVisits(ctx context.Context, a authctx.Principal, memberID, pregnancyID string) ([]service.PatientVisit, error)
	Postnatal(ctx context.Context, a authctx.Principal, memberID string) (service.PostnatalView, error)
	Neonatal(ctx context.Context, a authctx.Principal, memberID string) (service.NeonatalView, error)
}

// Handler serves the endpoints.
type Handler struct {
	svc    Maternal
	verify httpx.TokenVerifier
}

// New returns a Handler.
func New(svc Maternal, verify httpx.TokenVerifier) *Handler {
	return &Handler{svc: svc, verify: verify}
}

// Mount registers the routes. Authorization lives in the service.
func (h *Handler) Mount(mux *http.ServeMux) {
	auth := httpx.RequireAuth(h.verify)
	route := func(p string, f http.HandlerFunc) { mux.Handle(p, auth(f)) }
	route("POST /api/v1/patients/{patientId}/pregnancies", h.book)
	route("GET /api/v1/patients/{patientId}/pregnancies", h.list)
	route("GET /api/v1/pregnancies", h.listActive)
	route("GET /api/v1/reports/antenatal-register.csv", h.exportANCRegister)
	route("GET /api/v1/pregnancies/{id}", h.get)
	route("POST /api/v1/pregnancies/{id}/visits", h.visit)
	route("PUT /api/v1/pregnancies/{id}/outcome", h.outcome)
	route("POST /api/v1/pregnancies/{id}/postnatal-visits", h.postnatal)
	route("POST /api/v1/pregnancies/{id}/neonatal-visits", h.neonatal)
	route("PUT /api/v1/pregnancies/{id}/birth-care", h.birthCare)
	route("GET /api/v1/kia/due", h.due)
	route("GET /api/v1/kia/antenatal", h.kiaAntenatal)
	route("GET /api/v1/kia/antenatal/visits", h.kiaVisits)
	route("GET /api/v1/kia/postnatal", h.kiaPostnatal)
	route("GET /api/v1/kia/neonatal", h.kiaNeonatal)
}

func respond(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, status, v)
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := httpx.DecodeJSON(w, r, v); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid_json", "Permintaan tidak valid.")
		return false
	}
	return true
}

func alertsBody(a []domain.Alert) []map[string]any {
	out := make([]map[string]any, len(a))
	for i, x := range a {
		out[i] = map[string]any{"level": x.Level, "text": x.Text}
	}
	return out
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// ---- staff bodies (clinical wording, notes included) ----

func (h *Handler) pregnancyBody(p domain.Pregnancy, today string) map[string]any {
	week := domain.WeeksOn(p.LMP, today)
	m := map[string]any{"id": p.ID, "patient_id": p.PatientID, "status": p.Status, "lmp": p.LMP, "due_date": domain.DueDate(p.LMP), "gravida": p.Gravida, "para": p.Para, "risks": p.Risks,
		"pre_pregnancy_weight_kg": p.PreWeightKg, "height_cm": p.HeightCm, "facility_name": p.FacilityName, "outcome": nil}
	if p.Status == domain.StatusActive {
		m["week"], m["trimester"] = week, domain.Trimester(week)
	}
	if p.Outcome != nil {
		m["outcome"] = map[string]any{"date": p.Outcome.Date, "kind": p.Outcome.Kind, "note": p.Outcome.Note}
	}
	return m
}

func visitBody(v domain.Visit, alerts bool) map[string]any {
	m := map[string]any{"id": v.ID, "date": v.Date, "weeks": v.Weeks, "weight_kg": v.WeightKg, "bp_sys": v.BPSys, "bp_dia": v.BPDia, "lila_cm": v.LilaCm, "fundal_cm": v.FundalCm,
		"fhr": v.FHR, "hb": v.Hb, "td": v.Td, "checks": v.Checks, "note": v.Note, "shared_note": nilIfEmpty(v.SharedNote), "by": v.By}
	if alerts {
		m["alerts"] = alertsBody(domain.VisitAlerts(v))
	}
	return m
}

func postnatalBody(v domain.Postnatal, alerts []domain.Alert) map[string]any {
	return map[string]any{"id": v.ID, "date": v.Date, "window": v.Window, "bp_sys": v.BPSys, "bp_dia": v.BPDia, "temp_c": v.TempC, "lochia": v.Lochia, "fundus": v.Fundus, "feeding": v.Feeding,
		"vitamin_a": v.VitaminA, "family_planning": nilIfEmpty(v.FamilyPlanning), "signs": v.Signs, "note": v.Note, "by": v.By, "alerts": alertsBody(alerts)}
}

func neonatalBody(v domain.Neonatal, alerts []domain.Alert) map[string]any {
	return map[string]any{"id": v.ID, "date": v.Date, "window": v.Window, "weight_g": v.WeightG, "length_cm": v.LengthCm, "head_cm": v.HeadCm, "temp_c": v.TempC, "breaths_per_min": v.BreathsPerMin,
		"feeding": v.Feeding, "cord": v.Cord, "signs": v.Signs, "counselled": v.Counselled, "given_now": v.GivenNow, "referred": v.Referred, "note": v.Note, "by": v.By, "alerts": alertsBody(alerts)}
}

func birthCareBody(b domain.BirthCare) map[string]any {
	return map[string]any{"date": b.Date, "done": b.Done, "hepb0_batch_no": nilIfEmpty(b.Hepb0BatchNo), "birth_weight_g": b.BirthWeightG, "birth_length_cm": b.BirthLengthCm,
		"birth_head_cm": b.BirthHeadCm, "screenings": b.Screenings, "note": b.Note, "by": b.By}
}

func (h *Handler) listActive(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	qs := r.URL.Query()
	q := service.ListQuery{Cursor: qs.Get("cursor")}
	f := map[string]string{}
	switch v := qs.Get("anc_overdue"); v {
	case "", "false":
	case "true":
		q.OnlyOverdue = true
	default:
		f["anc_overdue"] = "must be true or false"
	}
	if v := qs.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			f["limit"] = "must be 1 to 100"
		}
		q.Limit = n
	}
	if len(f) > 0 {
		writeError(w, &domain.ValidationError{Fields: f})
		return
	}
	page, err := h.svc.ListActive(r.Context(), a, q)
	if err != nil {
		writeError(w, err)
		return
	}
	data := make([]map[string]any, len(page.Rows))
	for i, it := range page.Rows {
		p := it.Pregnancy
		data[i] = map[string]any{"id": p.ID, "patient_id": p.PatientID, "patient_name": p.PatientName, "lmp": p.LMP, "due_date": domain.DueDate(p.LMP), "week": it.Week, "trimester": it.Trimester,
			"gravida": p.Gravida, "para": p.Para, "risks": p.Risks, "anc_visits": it.Visits, "last_anc_date": nilIfEmpty(it.LastVisit), "anc_overdue": it.ANCOverdue}
	}
	respond(w, http.StatusOK, map[string]any{"data": data, "next_cursor": nilIfEmpty(page.Next)})
}

func (h *Handler) exportANCRegister(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	q := r.URL.Query()
	b, err := h.svc.ExportAntenatalRegister(r.Context(), a, q.Get("from"), q.Get("to"))
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="antenatal-register.csv"`)
	_, _ = w.Write(b) //nolint:gosec // a CSV attachment built by the service with formula-safe cells
}

func (h *Handler) book(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		LMP         string   `json:"lmp"`
		Gravida     int      `json:"gravida"`
		Para        int      `json:"para"`
		Risks       []string `json:"risks"`
		PreWeightKg *float64 `json:"pre_pregnancy_weight_kg"`
		HeightCm    *float64 `json:"height_cm"`
	}
	if !decode(w, r, &in) {
		return
	}
	p, err := h.svc.Book(r.Context(), a, r.PathValue("patientId"), service.BookInput{LMP: in.LMP, Gravida: in.Gravida, Para: in.Para, Risks: in.Risks, PreWeightKg: in.PreWeightKg, HeightCm: in.HeightCm})
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusCreated, h.pregnancyBody(p, h.svc.Today()))
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	list, err := h.svc.Pregnancies(r.Context(), a, r.PathValue("patientId"))
	if err != nil {
		writeError(w, err)
		return
	}
	data := make([]map[string]any, len(list))
	for i, p := range list {
		data[i] = h.pregnancyBody(p, h.svc.Today())
	}
	respond(w, http.StatusOK, map[string]any{"data": data})
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	d, err := h.svc.Get(r.Context(), a, r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	body := h.pregnancyBody(d.Pregnancy, d.Today)
	visits := make([]map[string]any, len(d.Visits))
	for i, v := range d.Visits {
		visits[i] = visitBody(v, true)
	}
	body["visits"] = visits
	progress := []map[string]any{}
	for _, p := range domain.ProgressOf(d.Visits) {
		progress = append(progress, map[string]any{"trimester": p.Trimester, "done": p.Done, "required": p.Required})
	}
	body["progress"] = progress
	pn, kn := []map[string]any{}, []map[string]any{}
	for _, v := range d.Postnatal {
		pn = append(pn, postnatalBody(v, domain.PostnatalAlerts(v)))
	}
	for _, v := range d.Neonatal {
		kn = append(kn, neonatalBody(v, domain.NeonatalAlerts(v)))
	}
	body["postnatal_visits"], body["neonatal_visits"], body["birth_care"] = pn, kn, nil
	if d.BirthCare != nil {
		body["birth_care"] = birthCareBody(*d.BirthCare)
	}
	respond(w, http.StatusOK, body)
}

func (h *Handler) visit(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		Date       string         `json:"date"`
		WeightKg   *float64       `json:"weight_kg"`
		BPSys      *int           `json:"bp_sys"`
		BPDia      *int           `json:"bp_dia"`
		LilaCm     *float64       `json:"lila_cm"`
		FundalCm   *float64       `json:"fundal_cm"`
		FHR        *int           `json:"fhr"`
		Hb         *float64       `json:"hb"`
		Td         bool           `json:"td"`
		Checks     []domain.Check `json:"checks"`
		Note       string         `json:"note"`
		SharedNote *string        `json:"shared_note"`
	}
	if !decode(w, r, &in) {
		return
	}
	si := service.VisitInput{Date: in.Date, WeightKg: in.WeightKg, LilaCm: in.LilaCm, FundalCm: in.FundalCm, Hb: in.Hb, BPSys: in.BPSys, BPDia: in.BPDia, FHR: in.FHR, Td: in.Td, Checks: in.Checks, Note: in.Note}
	if in.SharedNote != nil {
		si.SharedNote = *in.SharedNote
	}
	v, alerts, err := h.svc.AddVisit(r.Context(), a, r.PathValue("id"), si)
	if err != nil {
		writeError(w, err)
		return
	}
	body := visitBody(v, false)
	body["alerts"] = alertsBody(alerts)
	respond(w, http.StatusCreated, body)
}

func (h *Handler) outcome(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		Status string `json:"status"`
		Date   string `json:"date"`
		Kind   string `json:"kind"`
		Note   string `json:"note"`
	}
	if !decode(w, r, &in) {
		return
	}
	p, err := h.svc.Close(r.Context(), a, r.PathValue("id"), in.Status, domain.Outcome{Date: in.Date, Kind: in.Kind, Note: in.Note})
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusOK, h.pregnancyBody(p, h.svc.Today()))
}

func (h *Handler) postnatal(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		Date           string   `json:"date"`
		BPSys          *int     `json:"bp_sys"`
		BPDia          *int     `json:"bp_dia"`
		TempC          *float64 `json:"temp_c"`
		Lochia         string   `json:"lochia"`
		Fundus         string   `json:"fundus"`
		Feeding        string   `json:"feeding"`
		VitaminA       bool     `json:"vitamin_a"`
		FamilyPlanning string   `json:"family_planning"`
		Signs          []string `json:"signs"`
		Note           string   `json:"note"`
	}
	if !decode(w, r, &in) {
		return
	}
	v, alerts, err := h.svc.AddPostnatal(r.Context(), a, r.PathValue("id"), service.PostnatalInput{Date: in.Date, BPSys: in.BPSys, BPDia: in.BPDia, TempC: in.TempC, Lochia: in.Lochia,
		Fundus: in.Fundus, Feeding: in.Feeding, VitaminA: in.VitaminA, FamilyPlanning: in.FamilyPlanning, Signs: in.Signs, Note: in.Note})
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusCreated, postnatalBody(v, alerts))
}

func (h *Handler) neonatal(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		Date          string   `json:"date"`
		WeightG       *int     `json:"weight_g"`
		LengthCm      *float64 `json:"length_cm"`
		HeadCm        *float64 `json:"head_cm"`
		TempC         *float64 `json:"temp_c"`
		BreathsPerMin *int     `json:"breaths_per_min"`
		Feeding       string   `json:"feeding"`
		Cord          string   `json:"cord"`
		Signs         []string `json:"signs"`
		Counselled    bool     `json:"counselled"`
		GivenNow      []string `json:"given_now"`
		Referred      bool     `json:"referred"`
		Note          string   `json:"note"`
	}
	if !decode(w, r, &in) {
		return
	}
	v, alerts, err := h.svc.AddNeonatal(r.Context(), a, r.PathValue("id"), service.NeonatalInput{Date: in.Date, WeightG: in.WeightG, BreathsPerMin: in.BreathsPerMin, LengthCm: in.LengthCm,
		HeadCm: in.HeadCm, TempC: in.TempC, Feeding: in.Feeding, Cord: in.Cord, Signs: in.Signs, GivenNow: in.GivenNow, Counselled: in.Counselled, Referred: in.Referred, Note: in.Note})
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusCreated, neonatalBody(v, alerts))
}

func (h *Handler) birthCare(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	var in struct {
		Date          string            `json:"date"`
		Done          map[string]bool   `json:"done"`
		Hepb0BatchNo  string            `json:"hepb0_batch_no"`
		BirthWeightG  *int              `json:"birth_weight_g"`
		BirthLengthCm *float64          `json:"birth_length_cm"`
		BirthHeadCm   *float64          `json:"birth_head_cm"`
		Screenings    map[string]string `json:"screenings"`
		Note          string            `json:"note"`
	}
	if !decode(w, r, &in) {
		return
	}
	b, err := h.svc.SaveBirthCare(r.Context(), a, r.PathValue("id"), service.BirthCareInput{Date: in.Date, Done: in.Done, Hepb0BatchNo: in.Hepb0BatchNo, BirthWeightG: in.BirthWeightG,
		BirthLengthCm: in.BirthLengthCm, BirthHeadCm: in.BirthHeadCm, Screenings: in.Screenings, Note: in.Note})
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusOK, birthCareBody(b))
}

func (h *Handler) due(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	items, err := h.svc.Due(r.Context(), a)
	if err != nil {
		writeError(w, err)
		return
	}
	data := make([]map[string]any, len(items))
	for i, it := range items {
		data[i] = map[string]any{"pregnancy_id": it.Pregnancy.ID, "patient_id": it.Pregnancy.PatientID, "patient_name": it.Pregnancy.PatientName, "birth_date": it.Pregnancy.Outcome.Date, "day": it.Day,
			"live_birth": it.Pregnancy.IsLiveBirth(), "kf_due": orEmpty(it.KFDue), "kf_missed": orEmpty(it.KFMissed), "kn_due": orEmpty(it.KNDue), "kn_missed": orEmpty(it.KNMissed)}
	}
	respond(w, http.StatusOK, map[string]any{"data": data})
}

func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// ---- patient app ----

func member(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.URL.Query().Get("family_member_id")
	if id == "" {
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", map[string]string{"family_member_id": "wajib diisi"})
		return "", false
	}
	return id, true
}

func (h *Handler) kiaAntenatal(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	id, ok := member(w, r)
	if !ok {
		return
	}
	v, err := h.svc.Antenatal(r.Context(), a, id)
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusOK, map[string]any{"pregnancy": v})
}

func (h *Handler) kiaVisits(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	id, ok := member(w, r)
	if !ok {
		return
	}
	v, err := h.svc.AntenatalVisits(r.Context(), a, id, r.URL.Query().Get("pregnancy_id"))
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusOK, map[string]any{"data": v})
}

func (h *Handler) kiaPostnatal(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	id, ok := member(w, r)
	if !ok {
		return
	}
	v, err := h.svc.Postnatal(r.Context(), a, id)
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusOK, v)
}

func (h *Handler) kiaNeonatal(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	id, ok := member(w, r)
	if !ok {
		return
	}
	v, err := h.svc.Neonatal(r.Context(), a, id)
	if err != nil {
		writeError(w, err)
		return
	}
	respond(w, http.StatusOK, v)
}

func writeError(w http.ResponseWriter, err error) {
	var ve *domain.ValidationError
	switch {
	case errors.As(err, &ve):
		httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "validation_failed", "Data tidak valid.", ve.Fields)
	case errors.Is(err, domain.ErrPatientNotFound):
		httpx.Error(w, http.StatusNotFound, "patient_not_found", "Pasien tidak ditemukan.")
	case errors.Is(err, domain.ErrPregnancyNotFound):
		httpx.Error(w, http.StatusNotFound, "pregnancy_not_found", "Data kehamilan tidak ditemukan.")
	case errors.Is(err, domain.ErrFamilyMemberNotFound):
		httpx.Error(w, http.StatusNotFound, "family_member_not_found", "Anggota keluarga tidak ditemukan.")
	case errors.Is(err, domain.ErrPregnancyActive):
		httpx.Error(w, http.StatusConflict, "pregnancy_active_exists", "Pasien sudah memiliki catatan kehamilan yang aktif.")
	case errors.Is(err, domain.ErrPregnancyClosed):
		httpx.Error(w, http.StatusConflict, "pregnancy_closed", "Kehamilan ini sudah ditutup.")
	case errors.Is(err, domain.ErrVisitExistsForDay):
		httpx.Error(w, http.StatusConflict, "visit_exists_for_day", "Kunjungan pada hari ini sudah tercatat.")
	case errors.Is(err, domain.ErrDateBeforeLMP):
		httpx.Error(w, http.StatusUnprocessableEntity, "date_before_lmp", "Tanggal sebelum hari pertama haid terakhir.")
	case errors.Is(err, domain.ErrNotDelivered):
		httpx.Error(w, http.StatusUnprocessableEntity, "not_delivered", "Kunjungan nifas hanya untuk ibu yang sudah melahirkan.")
	case errors.Is(err, domain.ErrNotLiveBirth):
		httpx.Error(w, http.StatusUnprocessableEntity, "not_live_birth", "Kunjungan neonatal hanya untuk bayi yang lahir hidup.")
	case errors.Is(err, domain.ErrAfterPostnatalPeriod):
		httpx.Error(w, http.StatusUnprocessableEntity, "after_postnatal_period", "Sudah lebih dari 42 hari setelah persalinan.")
	case errors.Is(err, domain.ErrAfterNeonatalPeriod):
		httpx.Error(w, http.StatusUnprocessableEntity, "after_neonatal_period", "Sudah lebih dari 28 hari setelah kelahiran.")
	case errors.Is(err, service.ErrBPRequired):
		httpx.Error(w, http.StatusUnprocessableEntity, "bp_required", "Tekanan darah wajib diukur pada setiap kunjungan nifas.")
	case errors.Is(err, domain.ErrMemberSexNotFemale):
		httpx.Error(w, http.StatusUnprocessableEntity, "member_sex_not_female", "Data kehamilan hanya untuk anggota keluarga perempuan.")
	case errors.Is(err, domain.ErrForbidden):
		httpx.Error(w, http.StatusForbidden, "forbidden", "Anda tidak memiliki akses.")
	default:
		slog.Error("maternal request failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal", "Terjadi kesalahan pada server.")
	}
}
