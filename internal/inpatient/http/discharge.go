package inpatienthttp

import (
	"net/http"
	"time"

	"github.com/sangmul/medikmu-backend/internal/inpatient/domain"
	"github.com/sangmul/medikmu-backend/internal/inpatient/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// Discharging is the part of the service that serves discharge, charges and the stay's bill.
type Discharging interface {
	Discharge(ctx ctx, a authctx.Principal, id string) (service.DischargeView, error)
	SaveDischarge(ctx ctx, a authctx.Principal, id string, in domain.DischargeSave) (service.DischargeView, error)
	SignDischarge(ctx ctx, a authctx.Principal, id string) (service.DischargeView, error)
	TickStep(ctx ctx, a authctx.Principal, id, step string, on bool) (service.DischargeView, error)
	SetFollowUp(ctx ctx, a authctx.Principal, id string, in service.FollowUpInput) (service.DischargeView, error)
	Leave(ctx ctx, a authctx.Principal, id string) (domain.Admission, error)
	DischargeLetter(ctx ctx, a authctx.Principal, id string) (service.Letter, error)
	ServicePrices(ctx ctx, a authctx.Principal) ([]domain.ServicePrice, error)
	Charge(ctx ctx, a authctx.Principal, id string, in service.ChargeInput) (service.Charged, error)
	ChargeRoomDays(ctx ctx, a authctx.Principal, id string) (service.RoomDays, error)
	Bill(ctx ctx, a authctx.Principal, id string) (service.BillView, error)
}

// WithDischarge serves the discharge, charge and bill endpoints.
func WithDischarge(d Discharging) Option { return func(h *Handler) { h.dis = d } }

func (h *Handler) mountDischarge(mux *http.ServeMux, auth func(http.Handler) http.Handler, idem func(http.Handler) http.Handler) {
	if h.dis == nil {
		return
	}
	f := func(fn http.HandlerFunc) http.Handler { return auth(fn) }
	const base = "/api/v1/inpatient/admissions/{id}"
	mux.Handle("GET "+base+"/discharge", f(h.getDischarge))
	mux.Handle("PUT "+base+"/discharge", f(h.putDischarge))
	mux.Handle("POST "+base+"/discharge/sign", f(h.signDischarge))
	mux.Handle("PUT "+base+"/discharge/steps/{step}", f(h.tickStep))
	mux.Handle("PUT "+base+"/discharge/follow-up", f(h.followUp))
	mux.Handle("POST "+base+"/leave", f(h.leave))
	mux.Handle("GET "+base+"/discharge-letter", f(h.letter))
	mux.Handle("GET /api/v1/inpatient/service-prices", f(h.prices))
	mux.Handle("POST "+base+"/charges", auth(idem(http.HandlerFunc(h.charge))))
	mux.Handle("POST "+base+"/charges/room-days", f(h.roomDays))
	mux.Handle("GET "+base+"/bill", f(h.bill))
}

func stampBody(s *domain.Stamp) any {
	if s == nil {
		return nil
	}
	return map[string]any{"at": ts(s.At), "by": s.By}
}

func followUpBody(f *domain.FollowUp) any {
	if f == nil {
		return nil
	}
	return map[string]any{"at": ts(f.At), "doctor": f.Doctor, "note": nz(f.Note)}
}

func medsBody(meds []domain.HomeMed) []map[string]any {
	return slice(meds, func(m domain.HomeMed) map[string]any {
		return map[string]any{"name": m.Name, "instruction": m.Instruction, "qty": m.Qty}
	})
}

func dischargeBody(v service.DischargeView) map[string]any {
	f := v.File
	return map[string]any{
		"file": map[string]any{
			"diagnosis": f.Diagnosis, "condition": f.Condition, "done": f.Done, "advice": f.Advice, "home_meds": medsBody(f.HomeMeds),
			"follow_up": followUpBody(f.FollowUp), "signed": stampBody(f.Signed), "meds_prepared": stampBody(f.MedsPrepared), "explained": stampBody(f.Explained),
			"belongings": stampBody(f.Belongings), "left": stampBody(f.Left),
		},
		"checklist": slice(v.Checklist, func(c domain.ChecklistItem) map[string]any {
			return map[string]any{"id": c.ID, "label": c.Label, "done": c.Done, "note": c.Note, "required": c.Required}
		}),
		"blockers": v.Blockers, "can_leave": v.CanLeave,
	}
}

func (h *Handler) respondDischarge(w http.ResponseWriter, v service.DischargeView, err error) {
	if err != nil {
		writeError(w, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, dischargeBody(v))
}

func (h *Handler) getDischarge(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	v, err := h.dis.Discharge(r.Context(), who, r.PathValue("id"))
	h.respondDischarge(w, v, err)
}

func (h *Handler) putDischarge(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Diagnosis *string `json:"diagnosis"`
		Condition *string `json:"condition"`
		Done      *string `json:"done"`
		Advice    *string `json:"advice"`
		HomeMeds  *[]struct {
			Name        string `json:"name"`
			Instruction string `json:"instruction"`
			Qty         string `json:"qty"`
		} `json:"home_meds"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		bad(w)
		return
	}
	in := domain.DischargeSave{Diagnosis: req.Diagnosis, Condition: req.Condition, Done: req.Done, Advice: req.Advice}
	if req.HomeMeds != nil {
		meds := make([]domain.HomeMed, len(*req.HomeMeds))
		for i, m := range *req.HomeMeds {
			meds[i] = domain.HomeMed{Name: m.Name, Instruction: m.Instruction, Qty: m.Qty}
		}
		in.HomeMeds = &meds
	}
	v, err := h.dis.SaveDischarge(r.Context(), who, r.PathValue("id"), in)
	h.respondDischarge(w, v, err)
}

func (h *Handler) signDischarge(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	v, err := h.dis.SignDischarge(r.Context(), who, r.PathValue("id"))
	h.respondDischarge(w, v, err)
}

func (h *Handler) tickStep(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		On *bool `json:"on"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil || req.On == nil {
		bad(w)
		return
	}
	v, err := h.dis.TickStep(r.Context(), who, r.PathValue("id"), r.PathValue("step"), *req.On)
	h.respondDischarge(w, v, err)
}

func (h *Handler) followUp(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		At       time.Time `json:"at"`
		DoctorID string    `json:"doctor_user_id"`
		Note     *string   `json:"note"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		bad(w)
		return
	}
	in := service.FollowUpInput{At: req.At, DoctorID: req.DoctorID}
	if req.Note != nil {
		in.Note = *req.Note
	}
	v, err := h.dis.SetFollowUp(r.Context(), who, r.PathValue("id"), in)
	h.respondDischarge(w, v, err)
}

func (h *Handler) leave(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	a, err := h.dis.Leave(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{"admission": map[string]any{
		"id": a.ID, "status": a.Status, "discharged_at": tsp(a.DischargedAt), "discharge_note": a.DischargeNote,
		"bed": map[string]any{"name": a.BedName, "status": domain.StatusCleaning},
	}})
}

func (h *Handler) letter(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	l, err := h.dis.DischargeLetter(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	a, f := l.Admission, l.File
	var mrn any
	if l.MRN != "" {
		mrn = l.MRN
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{
		"facility":         map[string]any{"name": l.Facility.Name, "address": l.Facility.Address, "phone": l.Facility.Phone},
		"admission_number": a.Number,
		"patient":          map[string]any{"name": a.Name, "age": a.Age, "sex": a.Sex, "mrn": mrn},
		"admitted_at":      ts(a.AdmittedAt), "discharged_at": tsp(a.DischargedAt), "stay_days": l.StayDays, "bed": l.BedName,
		"diagnosis": f.Diagnosis, "condition": f.Condition, "done": f.Done, "advice": f.Advice, "home_meds": medsBody(f.HomeMeds),
		"follow_up": followUpBody(f.FollowUp), "signed_by": f.Signed.By, "signed_at": ts(f.Signed.At),
	})
}

func (h *Handler) prices(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	ps, err := h.dis.ServicePrices(r.Context(), who)
	if err != nil {
		writeError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"data": slice(ps, func(p domain.ServicePrice) map[string]any {
		return map[string]any{"code": p.Code, "label": p.Label, "amount": p.Amount, "kind": p.Kind}
	})})
}

func billRef(b domain.BillInfo, sep string) map[string]any {
	return map[string]any{"id": b.ID, "number": b.Number, "status": b.Status, "total": b.Total, "covered": b.Covered, "payable": b.Payable, "sep": nz(sep)}
}

func billLine(l domain.BillLine) map[string]any {
	return map[string]any{"id": l.ID, "label": l.Label, "amount": l.Amount, "kind": l.Kind, "covered": l.Covered, "ref": nz(l.Ref), "date": nz(l.Date)}
}

func (h *Handler) charge(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Label  string `json:"label"`
		Amount int64  `json:"amount"`
		Qty    int    `json:"qty"`
		Kind   string `json:"kind"`
		Date   string `json:"date"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		bad(w)
		return
	}
	c, err := h.dis.Charge(r.Context(), who, r.PathValue("id"), service.ChargeInput{Label: req.Label, Amount: req.Amount, Qty: req.Qty, Kind: req.Kind, Date: req.Date})
	if err != nil {
		writeError(w, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusCreated, map[string]any{"bill": billRef(c.Bill, c.SEP), "line": billLine(c.Line)})
}

func (h *Handler) roomDays(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	d, err := h.dis.ChargeRoomDays(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	var bill any
	if d.Bill.ID != "" {
		bill = map[string]any{"id": d.Bill.ID, "total": d.Bill.Total}
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{"added": d.Added, "charged_days": d.ChargedDays, "bill": bill})
}

func (h *Handler) bill(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	v, err := h.dis.Bill(r.Context(), who, r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	var bill any
	lines := []map[string]any{}
	if v.Bill != nil {
		bill = billRef(*v.Bill, v.Admission.SEP)
		lines = slice(v.Bill.Lines, billLine)
	}
	var pkg, left any
	if v.Package != nil {
		pkg = *v.Package
	}
	if v.LeftInPkg != nil {
		left = *v.LeftInPkg
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{
		"bill": bill, "lines": lines,
		"by_day": slice(v.ByDay, func(d service.DayRow) map[string]any {
			return map[string]any{"date": d.Date, "room_and_care": d.Room, "doctor": d.Doctor, "medicines": d.Medicines, "tests": d.Tests, "other": d.Other, "total": d.Sum}
		}),
		"total": v.Total, "covered": v.Covered, "to_pay": v.ToPay,
		"bpjs": map[string]any{"is_bpjs": v.IsBPJS, "package": pkg, "left_in_package": left, "cost": v.Total},
		"checks": slice(v.Checks, func(c domain.ChecklistItem) map[string]any {
			return map[string]any{"label": c.Label, "ok": c.Done, "note": c.Note}
		}),
	})
}
