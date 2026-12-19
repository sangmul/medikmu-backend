package inpatienthttp

import (
	"net/http"
	"strconv"

	"github.com/sangmul/medikmu-backend/internal/inpatient/domain"
	"github.com/sangmul/medikmu-backend/internal/inpatient/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// Referrals is the part of the service that serves referrals.
type Referrals interface {
	CreateOutgoing(ctx ctx, a authctx.Principal, in service.OutgoingInput) (domain.Referral, error)
	HospitalAccepts(ctx ctx, a authctx.Principal, id, acceptedBy string) (domain.Referral, error)
	Dispatch(ctx ctx, a authctx.Principal, id string, amb domain.Ambulance) (domain.Referral, error)
	Arrived(ctx ctx, a authctx.Principal, id string) (domain.ArrivedResult, error)
	AddSummary(ctx ctx, a authctx.Principal, id, text string) (domain.Referral, error)
	ReadSummary(ctx ctx, a authctx.Principal, id string) (domain.Referral, error)
	CancelOutgoing(ctx ctx, a authctx.Principal, id string) (domain.Referral, error)
	CreateIncoming(ctx ctx, a authctx.Principal, in service.IncomingInput) (domain.Referral, error)
	SetChecks(ctx ctx, a authctx.Principal, id string, c domain.RefChecks) (domain.Referral, error)
	AcceptIncoming(ctx ctx, a authctx.Principal, id, bedID, doctorID string) (service.AcceptResult, error)
	DeclineIncoming(ctx ctx, a authctx.Principal, id, reason string) (domain.Referral, error)
	Referrals(ctx ctx, a authctx.Principal, f domain.ReferralFilter) (service.ReferralPage, error)
}

// WithReferrals serves the referral endpoints.
func WithReferrals(r Referrals) Option { return func(h *Handler) { h.ref = r } }

func (h *Handler) mountReferrals(mux *http.ServeMux, auth func(http.Handler) http.Handler) {
	if h.ref == nil {
		return
	}
	f := func(fn http.HandlerFunc) http.Handler { return auth(fn) }
	mux.Handle("GET /api/v1/referrals", f(h.listReferrals))
	mux.Handle("POST /api/v1/referrals/outgoing", f(h.createOutgoing))
	mux.Handle("POST /api/v1/referrals/outgoing/{id}/hospital-accepts", f(h.hospitalAccepts))
	mux.Handle("POST /api/v1/referrals/outgoing/{id}/ambulance", f(h.dispatch))
	mux.Handle("POST /api/v1/referrals/outgoing/{id}/arrived", f(h.arrived))
	mux.Handle("POST /api/v1/referrals/outgoing/{id}/summary", f(h.addSummary))
	mux.Handle("POST /api/v1/referrals/{id}/summary/read", f(h.readSummary))
	mux.Handle("POST /api/v1/referrals/outgoing/{id}/cancel", f(h.cancelOutgoing))
	mux.Handle("POST /api/v1/referrals/incoming", f(h.createIncoming))
	mux.Handle("PUT /api/v1/referrals/incoming/{id}/checks", f(h.setChecks))
	mux.Handle("POST /api/v1/referrals/incoming/{id}/accept", f(h.acceptIncoming))
	mux.Handle("POST /api/v1/referrals/incoming/{id}/decline", f(h.declineIncoming))
}

func referralBody(r domain.Referral) map[string]any {
	events := slice(r.Events, func(e domain.Event) map[string]any { return map[string]any{"at": ts(e.At), "text": e.Text} })
	var letter, amb, checks, sum any
	if r.Letter != nil {
		letter = map[string]any{"diagnosis": r.Letter.Diagnosis, "done": r.Letter.Done, "medicines": r.Letter.Medicines, "allergy": r.Letter.Allergy, "signed_by": r.Letter.SignedBy}
	}
	if r.Ambulance != nil {
		amb = map[string]any{"driver": r.Ambulance.Driver, "plate": r.Ambulance.Plate, "crew": nz(r.Ambulance.Crew)}
	}
	if r.Checks != nil {
		checks = map[string]any{"bed": r.Checks.Bed, "doctor": r.Checks.Doctor}
	}
	if r.Summary != nil {
		sum = map[string]any{"text": r.Summary.Text, "read": r.Summary.Read}
	}
	return map[string]any{
		"id": r.ID, "direction": r.Direction, "admission_id": nz(r.AdmissionID), "patient_name": r.PatientName, "age": r.Age, "sex": r.Sex, "reason": r.Reason,
		"urgent": r.Urgent, "facility": r.Facility, "status": r.Status, "created_at": ts(r.CreatedAt), "events": events, "letter": letter, "ambulance": amb,
		"accepted_by": nz(r.AcceptedBy), "checks": checks, "declined_reason": nz(r.DeclinedReason), "summary_from_hospital": sum, "admission_created_id": nz(r.AdmissionCreatedID),
	}
}

func (h *Handler) referralResult(w http.ResponseWriter, status int, r domain.Referral, err error) {
	if err != nil {
		writeError(w, err)
		return
	}
	noStore(w)
	httpx.JSON(w, status, referralBody(r))
}

func (h *Handler) listReferrals(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	f := domain.ReferralFilter{Direction: q.Get("direction"), Status: q.Get("status"), AdmissionID: q.Get("admission_id"), Cursor: q.Get("cursor")}
	fields := map[string]string{}
	if f.Direction != "" && f.Direction != domain.RefIn && f.Direction != domain.RefOut {
		fields["direction"] = "harus in atau out"
	}
	if v := q.Get("open"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			fields["open"] = "harus true atau false"
		}
		f.OpenOnly = b
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			fields["limit"] = "harus berupa angka"
		}
		f.Limit = n
	}
	if len(fields) > 0 {
		writeError(w, &domain.ValidationError{Fields: fields})
		return
	}
	page, err := h.ref.Referrals(r.Context(), who, f)
	if err != nil {
		writeError(w, err)
		return
	}
	var next any
	if page.Next != "" {
		next = page.Next
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{"data": slice(page.Data, referralBody), "next_cursor": next})
}

func (h *Handler) createOutgoing(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		AdmissionID *string `json:"admission_id"`
		PatientName string  `json:"patient_name"`
		Age         string  `json:"age"`
		Sex         string  `json:"sex"`
		Reason      string  `json:"reason"`
		Urgent      bool    `json:"urgent"`
		Facility    string  `json:"facility"`
		Letter      struct {
			Diagnosis string `json:"diagnosis"`
			Done      string `json:"done"`
			Medicines string `json:"medicines"`
			Allergy   string `json:"allergy"`
		} `json:"letter"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		bad(w)
		return
	}
	in := service.OutgoingInput{PatientName: req.PatientName, Age: req.Age, Sex: req.Sex, Reason: req.Reason, Urgent: req.Urgent, Facility: req.Facility,
		Letter: domain.Letter{Diagnosis: req.Letter.Diagnosis, Done: req.Letter.Done, Medicines: req.Letter.Medicines, Allergy: req.Letter.Allergy}}
	if req.AdmissionID != nil {
		in.AdmissionID = *req.AdmissionID
	}
	ref, err := h.ref.CreateOutgoing(r.Context(), who, in)
	h.referralResult(w, http.StatusCreated, ref, err)
}

func (h *Handler) hospitalAccepts(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		AcceptedBy string `json:"accepted_by"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		bad(w)
		return
	}
	ref, err := h.ref.HospitalAccepts(r.Context(), who, r.PathValue("id"), req.AcceptedBy)
	h.referralResult(w, http.StatusOK, ref, err)
}

func (h *Handler) dispatch(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Driver string `json:"driver"`
		Plate  string `json:"plate"`
		Crew   string `json:"crew"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		bad(w)
		return
	}
	ref, err := h.ref.Dispatch(r.Context(), who, r.PathValue("id"), domain.Ambulance{Driver: req.Driver, Plate: req.Plate, Crew: req.Crew})
	h.referralResult(w, http.StatusOK, ref, err)
}

func (h *Handler) arrived(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	res, err := h.ref.Arrived(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	var adm, bed any
	if a := res.Admission; a != nil {
		adm = map[string]any{"id": a.ID, "status": a.Status, "discharge_note": nz(a.DischargeNote)}
		bed = map[string]any{"name": a.BedName, "status": domain.StatusCleaning}
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{"referral": map[string]any{"id": res.Referral.ID, "status": res.Referral.Status}, "admission": adm, "bed": bed})
}

func (h *Handler) addSummary(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Text string `json:"text"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		bad(w)
		return
	}
	ref, err := h.ref.AddSummary(r.Context(), who, r.PathValue("id"), req.Text)
	h.referralResult(w, http.StatusOK, ref, err)
}

func (h *Handler) readSummary(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	ref, err := h.ref.ReadSummary(r.Context(), who, r.PathValue("id"))
	h.referralResult(w, http.StatusOK, ref, err)
}

func (h *Handler) cancelOutgoing(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	ref, err := h.ref.CancelOutgoing(r.Context(), who, r.PathValue("id"))
	h.referralResult(w, http.StatusOK, ref, err)
}

func (h *Handler) createIncoming(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		PatientName string `json:"patient_name"`
		Age         string `json:"age"`
		Sex         string `json:"sex"`
		Reason      string `json:"reason"`
		Urgent      bool   `json:"urgent"`
		Facility    string `json:"facility"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		bad(w)
		return
	}
	ref, err := h.ref.CreateIncoming(r.Context(), who, service.IncomingInput{PatientName: req.PatientName, Age: req.Age, Sex: req.Sex, Reason: req.Reason, Urgent: req.Urgent, Facility: req.Facility})
	h.referralResult(w, http.StatusCreated, ref, err)
}

func (h *Handler) setChecks(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Bed    *bool `json:"bed"`
		Doctor *bool `json:"doctor"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil || req.Bed == nil || req.Doctor == nil {
		bad(w)
		return
	}
	ref, err := h.ref.SetChecks(r.Context(), who, r.PathValue("id"), domain.RefChecks{Bed: *req.Bed, Doctor: *req.Doctor})
	h.referralResult(w, http.StatusOK, ref, err)
}

func (h *Handler) acceptIncoming(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		BedID    string `json:"bed_id"`
		DoctorID string `json:"doctor_user_id"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		bad(w)
		return
	}
	res, err := h.ref.AcceptIncoming(r.Context(), who, r.PathValue("id"), req.BedID, req.DoctorID)
	if err != nil {
		writeError(w, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{
		"referral":  map[string]any{"id": res.Referral.ID, "status": res.Referral.Status, "bed": res.Referral.Bed},
		"admission": admissionBody(res.Admission),
	})
}

func (h *Handler) declineIncoming(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Reason string `json:"reason"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		bad(w)
		return
	}
	ref, err := h.ref.DeclineIncoming(r.Context(), who, r.PathValue("id"), req.Reason)
	h.referralResult(w, http.StatusOK, ref, err)
}
