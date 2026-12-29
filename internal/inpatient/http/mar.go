package inpatienthttp

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/inpatient/domain"
	"github.com/sangmul/medikmu-backend/internal/inpatient/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/idempotency"
)

// Medication is the part of the service that serves medication orders, the administration record and the medicines-due board.
type Medication interface {
	CreateMedOrder(ctx ctx, a authctx.Principal, admissionID string, in domain.MedOrderInput) (service.MedOrderView, error)
	ListMedOrders(ctx ctx, a authctx.Principal, admissionID, date string, includeStopped bool) ([]service.OrderSlots, error)
	StopMedOrder(ctx ctx, a authctx.Principal, admissionID, orderID, reason string) (service.MedOrderView, error)
	HoldMedOrder(ctx ctx, a authctx.Principal, admissionID, orderID string, release bool, reason string) (service.MedOrderView, error)
	GiveDose(ctx ctx, a authctx.Principal, admissionID string, in service.GiveInput) (domain.Dose, error)
	RecordNotGiven(ctx ctx, a authctx.Principal, admissionID string, in service.NotGivenInput) (domain.Dose, error)
	MedicinesDue(ctx ctx, a authctx.Principal, date, shift, ward string) (service.DueBoard, error)
}

// WithMedication serves the medication endpoints.
func WithMedication(m Medication) Option { return func(h *Handler) { h.med = m } }

func (h *Handler) mountMedication(mux *http.ServeMux, auth func(http.Handler) http.Handler, idem func(http.Handler) http.Handler) {
	if h.med == nil {
		return
	}
	f := func(fn http.HandlerFunc) http.Handler { return auth(fn) }
	const base = "/api/v1/inpatient/admissions/{id}"
	mux.Handle("POST "+base+"/medication-orders", f(h.createMedOrder))
	mux.Handle("GET "+base+"/medication-orders", f(h.listMedOrders))
	mux.Handle("POST "+base+"/medication-orders/{order_id}/stop", f(h.stopMedOrder))
	mux.Handle("POST "+base+"/medication-orders/{order_id}/hold", f(h.holdMedOrder))
	mux.Handle("POST "+base+"/doses", auth(idem(http.HandlerFunc(h.giveDose))))
	mux.Handle("POST "+base+"/doses/not-given", f(h.notGiven))
	mux.Handle("GET /api/v1/inpatient/medicines-due", f(h.medicinesDue))
	mux.Handle("GET /api/v1/inpatient/reference", f(h.reference))
}

func markBody(m *domain.Mark) any {
	if m == nil {
		return nil
	}
	return map[string]any{"at": ts(m.At), "by": m.By, "reason": m.Reason}
}

func medOrderBody(v service.MedOrderView) map[string]any {
	o := v.MedOrder
	var days any
	if o.Days != nil {
		days = *o.Days
	}
	times := o.Times()
	if times == nil {
		times = []string{}
	}
	return map[string]any{"id": o.ID, "product_id": o.ProductID, "name": o.Name, "strength": o.Strength, "unit": o.Unit, "route": o.Route, "freq": o.Freq, "times": times,
		"qty_per_dose": o.QtyPerDose, "note": nz(o.Note), "start_date": o.StartDate, "days": days, "day_of_course": v.DayOfCourse, "needs_second_check": o.NeedsSecondCheck,
		"ordered_by": person(o.OrderedByID, o.OrderedBy), "stopped": markBody(o.Stopped), "held": markBody(o.Held), "running": v.Running}
}

func doseBody(d domain.Dose) map[string]any {
	allocs := make([]map[string]any, len(d.Allocations))
	for i, a := range d.Allocations {
		allocs[i] = map[string]any{"batch_id": a.BatchID, "batch_no": a.BatchNo, "expiry": a.Expiry, "qty": a.Qty, "unit_cost": a.UnitCost}
	}
	var checker any
	if d.Checker != "" {
		checker = person(d.CheckerID, d.Checker)
	}
	return map[string]any{"id": d.ID, "order_id": d.OrderID, "slot": ts(d.Slot), "status": d.Status, "at": ts(d.At), "by": person(d.ByID, d.By), "checker": checker,
		"note": nz(d.Note), "qty": d.Qty, "allocations": allocs, "bill_line_id": nz(d.BillLineID)}
}

func slotBody(sv service.SlotView, withDose bool) map[string]any {
	b := map[string]any{"slot": ts(sv.Slot), "local": sv.Local, "state": sv.State}
	if withDose {
		var dose any
		if d := sv.Dose; d != nil {
			dose = map[string]any{"id": d.ID, "status": d.Status, "at": ts(d.At), "by": d.By, "checker": nz(d.Checker), "note": nz(d.Note)}
		}
		b["dose"] = dose
	}
	return b
}

func (h *Handler) createMedOrder(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		ProductID  string  `json:"product_id"`
		Route      string  `json:"route"`
		Freq       string  `json:"freq"`
		QtyPerDose int     `json:"qty_per_dose"`
		Note       *string `json:"note"`
		Days       *int    `json:"days"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		bad(w)
		return
	}
	note := ""
	if req.Note != nil {
		note = *req.Note
	}
	v, err := h.med.CreateMedOrder(r.Context(), who, r.PathValue("id"), domain.MedOrderInput{ProductID: req.ProductID, Route: req.Route, Freq: req.Freq, QtyPerDose: req.QtyPerDose, Note: note, Days: req.Days})
	if err != nil {
		writeError(w, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusCreated, medOrderBody(v))
}

func (h *Handler) listMedOrders(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	inc := q.Get("include")
	if inc != "" && inc != "stopped" {
		writeError(w, &domain.ValidationError{Fields: map[string]string{"include": "harus stopped"}})
		return
	}
	rows, err := h.med.ListMedOrders(r.Context(), who, r.PathValue("id"), q.Get("date"), inc == "stopped")
	if err != nil {
		writeError(w, err)
		return
	}
	items := make([]map[string]any, len(rows))
	for i, o := range rows {
		slots := make([]map[string]any, len(o.Slots))
		for j, s := range o.Slots {
			slots[j] = slotBody(s, true)
		}
		b := medOrderBody(o.MedOrderView)
		b["slots"] = slots
		items[i] = b
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{"data": items})
}

func (h *Handler) stopMedOrder(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Reason string `json:"reason"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		bad(w)
		return
	}
	v, err := h.med.StopMedOrder(r.Context(), who, r.PathValue("id"), r.PathValue("order_id"), req.Reason)
	if err != nil {
		writeError(w, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, medOrderBody(v))
}

func (h *Handler) holdMedOrder(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		Reason json.RawMessage `json:"reason"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		bad(w)
		return
	}
	release, reason := false, ""
	raw := strings.TrimSpace(string(req.Reason))
	switch raw {
	case "":
		writeError(w, &domain.ValidationError{Fields: map[string]string{"reason": "wajib: teks, atau null untuk melepas"}})
		return
	case "null":
		release = true
	default:
		if err := json.Unmarshal(req.Reason, &reason); err != nil {
			bad(w)
			return
		}
	}
	v, err := h.med.HoldMedOrder(r.Context(), who, r.PathValue("id"), r.PathValue("order_id"), release, reason)
	if err != nil {
		writeError(w, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, medOrderBody(v))
}

// parseSlot reads an optional RFC 3339 instant.
func parseSlot(raw *string) (*time.Time, error) {
	if raw == nil || *raw == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, *raw)
	if err != nil {
		return nil, &domain.ValidationError{Fields: map[string]string{"slot": "format RFC 3339"}}
	}
	return &t, nil
}

func (h *Handler) giveDose(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		OrderID string  `json:"order_id"`
		Slot    *string `json:"slot"`
		Checks  struct {
			IDChecked      bool    `json:"id_checked"`
			AllergyChecked bool    `json:"allergy_checked"`
			CheckerUserID  *string `json:"checker_user_id"`
			Note           *string `json:"note"`
		} `json:"checks"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		bad(w)
		return
	}
	slot, err := parseSlot(req.Slot)
	if err != nil {
		writeError(w, err)
		return
	}
	str := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	d, err := h.med.GiveDose(r.Context(), who, r.PathValue("id"), service.GiveInput{OrderID: req.OrderID, Slot: slot, IDChecked: req.Checks.IDChecked, AllergyChecked: req.Checks.AllergyChecked,
		CheckerID: str(req.Checks.CheckerUserID), Note: str(req.Checks.Note), HasIdemKey: strings.TrimSpace(r.Header.Get(idempotency.Header)) != ""})
	if err != nil {
		writeError(w, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusCreated, map[string]any{"dose": doseBody(d)})
}

func (h *Handler) notGiven(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	var req struct {
		OrderID string  `json:"order_id"`
		Slot    *string `json:"slot"`
		Reason  string  `json:"reason"`
	}
	if err := httpx.DecodeJSON(w, r, &req); err != nil {
		bad(w)
		return
	}
	slot, err := parseSlot(req.Slot)
	if err != nil {
		writeError(w, err)
		return
	}
	d, err := h.med.RecordNotGiven(r.Context(), who, r.PathValue("id"), service.NotGivenInput{OrderID: req.OrderID, Slot: slot, Reason: req.Reason})
	if err != nil {
		writeError(w, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusCreated, map[string]any{"dose": doseBody(d)})
}

func (h *Handler) medicinesDue(w http.ResponseWriter, r *http.Request) {
	who, _ := authctx.From(r.Context())
	q := r.URL.Query()
	b, err := h.med.MedicinesDue(r.Context(), who, q.Get("date"), q.Get("shift"), q.Get("ward"))
	if err != nil {
		writeError(w, err)
		return
	}
	rows := make([]map[string]any, len(b.Rows))
	for i, row := range b.Rows {
		slots := make([]map[string]any, len(row.Slots))
		for j, s := range row.Slots {
			slots[j] = slotBody(s, false)
		}
		o := row.Order.MedOrder
		rows[i] = map[string]any{
			"admission": map[string]any{"id": row.Admission.ID, "number": row.Admission.Number, "patient_name": row.Admission.PatientName, "bed": row.Admission.Bed},
			"order":     map[string]any{"id": o.ID, "name": o.Name, "strength": o.Strength, "route": o.Route, "needs_second_check": o.NeedsSecondCheck, "held": markBody(o.Held)},
			"slots":     slots,
		}
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{"summary": map[string]any{"soon": b.Summary.Soon, "late": b.Summary.Late, "given_today": b.Summary.GivenToday,
		"held_orders": b.Summary.HeldOrders}, "data": rows})
}

// reference is GET /inpatient/reference: the frequencies, routes and shifts the server uses, for the client's labels.
func (h *Handler) reference(w http.ResponseWriter, _ *http.Request) {
	freqs := make([]map[string]any, len(domain.FreqOrder))
	for i, f := range domain.FreqOrder {
		freqs[i] = map[string]any{"code": f, "times": domain.FreqTimes[f]}
	}
	shifts := []map[string]any{{"code": domain.ShiftMorning, "from": "07:00", "to": "13:59"}, {"code": domain.ShiftAfternoon, "from": "14:00", "to": "20:59"},
		{"code": domain.ShiftNight, "from": "21:00", "to": "06:59"}}
	httpx.JSON(w, http.StatusOK, map[string]any{"freqs": freqs, "routes": domain.MedRoutes, "shifts": shifts, "limits": map[string]any{
		"qty_per_dose_max": domain.MaxQtyPerDose, "days_max": domain.MaxCourseDays, "late_after_minutes": int(domain.LateAfter / time.Minute), "soon_within_minutes": int(domain.SoonWithin / time.Minute)}})
}
