package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/inpatient/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// WithMedication enables the medication orders and the administration record (#66): the order and dose store, the clinic pharmacy that
// serves the ward (stock FEFO) and the billing of each dose.
func WithMedication(st domain.MedStore, p domain.Pharmacy, b domain.DoseBilling) Option {
	return func(s *Service) { s.med, s.pharm, s.doseBill = st, p, b }
}

var (
	marReadRoles = []string{domain.RoleDoctor, domain.RoleNurse, domain.RoleAdmin}
	marDueRoles  = []string{domain.RoleNurse, domain.RoleDoctor, domain.RoleAdmin}
	marChecker   = map[string]bool{domain.RoleNurse: true, domain.RoleDoctor: true, "pharmacist": true}
)

func (s *Service) medBedside(ctx context.Context, a authctx.Principal, roles []string, id string) (domain.Admission, string, error) {
	if s.med == nil {
		return domain.Admission{}, "", errors.New("medication is not configured")
	}
	return s.bedside(ctx, a, roles, id)
}

func (s *Service) medOrder(ctx context.Context, a authctx.Principal, admissionID, orderID string) (domain.MedOrder, error) {
	if !validID(orderID) {
		return domain.MedOrder{}, domain.ErrOrderNotFound
	}
	return s.med.MedOrder(ctx, a.FacilityID, admissionID, orderID)
}

// MedOrderView is an order with the computed course day and running flag.
type MedOrderView struct {
	domain.MedOrder
	DayOfCourse int
	Running     bool
}

func (s *Service) orderView(o domain.MedOrder) MedOrderView {
	now := s.now()
	return MedOrderView{MedOrder: o, DayOfCourse: o.DayOfCourse(now, s.loc), Running: o.Running(now, s.loc)}
}

// CreateMedOrder is POST /inpatient/admissions/{id}/medication-orders (doctors only).
func (s *Service) CreateMedOrder(ctx context.Context, a authctx.Principal, admissionID string, in domain.MedOrderInput) (MedOrderView, error) {
	adm, by, err := s.medBedside(ctx, a, doctorOnly, admissionID)
	if err != nil {
		return MedOrderView{}, err
	}
	if s.pharm == nil {
		return MedOrderView{}, domain.ErrPharmacyDown
	}
	if adm.Status != domain.Admitted {
		return MedOrderView{}, domain.ErrNotAdmitted
	}
	in.Note = strings.TrimSpace(in.Note)
	if f := in.Validate(validID); len(f) > 0 {
		return MedOrderView{}, &domain.ValidationError{Fields: f}
	}
	p, ok, err := s.pharm.Product(ctx, a.FacilityID, in.ProductID)
	if err != nil {
		return MedOrderView{}, fmt.Errorf("product: %w", err)
	}
	if !ok || !p.Active {
		return MedOrderView{}, domain.ErrMedProductNotFound
	}
	adm = s.withAllergies(ctx, a, adm)
	if hit := domain.AllergyHit(adm.Allergies, p.Name, p.Group); hit != "" {
		return MedOrderView{}, &domain.AllergyConflictError{Allergy: hit}
	}
	now := s.now()
	o, err := s.med.CreateMedOrder(ctx, a.FacilityID, domain.NewMedOrder{AdmissionID: admissionID, ProductID: p.ID, Name: p.Name, Strength: p.Strength, Unit: p.Unit,
		Route: in.Route, Freq: in.Freq, Note: in.Note, QtyPerDose: in.QtyPerDose, StartDate: s.today(), Days: in.Days,
		NeedsSecondCheck: domain.NeedsSecondCheck(in.Route, p.Name, p.Controlled), ByID: a.UserID, ByName: by, Now: now})
	if err != nil {
		return MedOrderView{}, err
	}
	if err := s.recAdm(ctx, a, "inpatient.medication_order", adm, map[string]any{"order_id": o.ID, "product_id": o.ProductID}); err != nil {
		return MedOrderView{}, err
	}
	return s.orderView(o), nil
}

func medReason(reason string, required bool) (string, error) {
	reason = strings.TrimSpace(reason)
	if n := len([]rune(reason)); (required || reason != "") && (n < domain.MinMedReason || n > domain.MaxMedText) {
		return "", &domain.ValidationError{Fields: map[string]string{"reason": "3 sampai 300 karakter"}}
	}
	return reason, nil
}

// StopMedOrder is POST .../medication-orders/{order_id}/stop (doctors only).
func (s *Service) StopMedOrder(ctx context.Context, a authctx.Principal, admissionID, orderID, reason string) (MedOrderView, error) {
	adm, by, err := s.medBedside(ctx, a, doctorOnly, admissionID)
	if err != nil {
		return MedOrderView{}, err
	}
	if !validID(orderID) {
		return MedOrderView{}, domain.ErrOrderNotFound
	}
	if reason, err = medReason(reason, true); err != nil {
		return MedOrderView{}, err
	}
	o, err := s.med.StopMedOrder(ctx, a.FacilityID, admissionID, orderID, a.UserID, by, reason, s.now())
	if err != nil {
		return MedOrderView{}, err
	}
	if err := s.recAdm(ctx, a, "inpatient.medication_stop", adm, map[string]any{"order_id": o.ID, "product_id": o.ProductID}); err != nil {
		return MedOrderView{}, err
	}
	return s.orderView(o), nil
}

// HoldMedOrder is POST .../medication-orders/{order_id}/hold (doctors only). release true (a null reason) lifts the hold.
func (s *Service) HoldMedOrder(ctx context.Context, a authctx.Principal, admissionID, orderID string, release bool, reason string) (MedOrderView, error) {
	adm, by, err := s.medBedside(ctx, a, doctorOnly, admissionID)
	if err != nil {
		return MedOrderView{}, err
	}
	if !validID(orderID) {
		return MedOrderView{}, domain.ErrOrderNotFound
	}
	if release {
		reason = ""
	} else if reason, err = medReason(reason, true); err != nil {
		return MedOrderView{}, err
	}
	o, err := s.med.HoldMedOrder(ctx, a.FacilityID, admissionID, orderID, a.UserID, by, reason, s.now())
	if err != nil {
		return MedOrderView{}, err
	}
	action := "inpatient.medication_hold"
	if release {
		action = "inpatient.medication_release"
	}
	if err := s.recAdm(ctx, a, action, adm, map[string]any{"order_id": o.ID, "product_id": o.ProductID}); err != nil {
		return MedOrderView{}, err
	}
	return s.orderView(o), nil
}

// SlotView is one planned (or recorded) dose time of an order.
type SlotView struct {
	Slot  time.Time
	Local string
	State string
	Dose  *domain.Dose
}

// OrderSlots is one order with its slots of a day.
type OrderSlots struct {
	MedOrderView
	Slots []SlotView
}

func (s *Service) local(t time.Time) string { return t.In(s.loc).Format("2006-01-02 15:04") }

// dayWindow parses a local date (default today) and returns it with the instants that bound it.
func (s *Service) dayWindow(date string) (string, time.Time, time.Time, error) {
	if date == "" {
		date = s.today()
	}
	d, err := time.ParseInLocation("2006-01-02", date, s.loc)
	if err != nil {
		return "", time.Time{}, time.Time{}, &domain.ValidationError{Fields: map[string]string{"date": "format YYYY-MM-DD"}}
	}
	return date, d.UTC(), time.Date(d.Year(), d.Month(), d.Day()+1, 0, 0, 0, 0, s.loc).UTC(), nil
}

func doseAt(doses []domain.Dose, orderID string, slot time.Time) *domain.Dose {
	for i := range doses {
		if doses[i].OrderID == orderID && doses[i].Slot.Equal(slot) {
			return &doses[i]
		}
	}
	return nil
}

// ListMedOrders is GET /inpatient/admissions/{id}/medication-orders: the orders with the slots of one day and their states.
func (s *Service) ListMedOrders(ctx context.Context, a authctx.Principal, admissionID, date string, includeStopped bool) ([]OrderSlots, error) {
	adm, _, err := s.medBedside(ctx, a, marReadRoles, admissionID)
	if err != nil {
		return nil, err
	}
	date, from, to, err := s.dayWindow(date)
	if err != nil {
		return nil, err
	}
	orders, err := s.med.MedOrders(ctx, a.FacilityID, admissionID, includeStopped)
	if err != nil {
		return nil, err
	}
	doses, err := s.med.Doses(ctx, a.FacilityID, admissionID, from, to)
	if err != nil {
		return nil, err
	}
	now := s.now()
	out := make([]OrderSlots, 0, len(orders))
	for _, o := range orders {
		os := OrderSlots{MedOrderView: s.orderView(o), Slots: []SlotView{}}
		planned := o.PlannedSlots(date, s.loc)
		seen := map[int64]bool{} // by instant: times read from the database carry another location
		for _, sl := range planned {
			d := doseAt(doses, o.ID, sl)
			if d == nil && !os.Running {
				continue // a stopped or finished order has no open slots
			}
			seen[sl.UnixNano()] = true
			os.Slots = append(os.Slots, SlotView{Slot: sl, Local: s.local(sl), State: domain.SlotState(sl, now, d, o.Held != nil), Dose: d})
		}
		for i := range doses { // doses that are not on a planned time (prn)
			d := doses[i]
			if d.OrderID == o.ID && !seen[d.Slot.UnixNano()] {
				os.Slots = append(os.Slots, SlotView{Slot: d.Slot, Local: s.local(d.Slot), State: d.Status, Dose: &doses[i]})
			}
		}
		out = append(out, os)
	}
	if err := s.recAdm(ctx, a, "inpatient.medication_orders_list", adm, map[string]any{"count": len(out)}); err != nil {
		return nil, err
	}
	return out, nil
}

// GiveInput is POST /inpatient/admissions/{id}/doses.
type GiveInput struct {
	OrderID        string
	Slot           *time.Time
	IDChecked      bool
	AllergyChecked bool
	CheckerID      string
	Note           string
	HasIdemKey     bool
}

// planSlot applies the slot rules (checks 3): prn takes no slot and the real time is stored; others need a planned slot that is not recorded yet.
func (s *Service) planSlot(ctx context.Context, a authctx.Principal, o domain.MedOrder, slot *time.Time, now time.Time) (time.Time, error) {
	if o.Freq == "prn" {
		if slot != nil {
			return time.Time{}, domain.ErrSlotNotPlanned
		}
		return now.UTC().Truncate(time.Microsecond), nil
	}
	if slot == nil {
		return time.Time{}, domain.ErrSlotRequired
	}
	sl := slot.UTC().Truncate(time.Microsecond)
	if !o.IsPlanned(sl, s.loc) {
		return time.Time{}, domain.ErrSlotNotPlanned
	}
	if _, found, err := s.med.GetDose(ctx, a.FacilityID, o.ID, sl); err != nil {
		return time.Time{}, err
	} else if found {
		return time.Time{}, domain.ErrDoseRecorded
	}
	return sl, nil
}

// GiveDose is POST /inpatient/admissions/{id}/doses. The checks run in the order of the contract; stock, the dose and the charge are one
// transaction, so nothing changes unless every step passes.
func (s *Service) GiveDose(ctx context.Context, a authctx.Principal, admissionID string, in GiveInput) (domain.Dose, error) {
	adm, by, err := s.medBedside(ctx, a, bedsideRoles, admissionID)
	if err != nil {
		return domain.Dose{}, err
	}
	if s.pharm == nil || s.doseBill == nil {
		return domain.Dose{}, domain.ErrPharmacyDown
	}
	o, err := s.medOrder(ctx, a, admissionID, in.OrderID)
	if err != nil {
		return domain.Dose{}, err
	}
	if adm.Status != domain.Admitted {
		return domain.Dose{}, domain.ErrNotAdmitted
	}
	now := s.now()
	if err := o.Blocked(now, s.loc); err != nil {
		return domain.Dose{}, err
	}
	if o.Freq == "prn" && !in.HasIdemKey {
		return domain.Dose{}, &domain.ValidationError{Fields: map[string]string{"idempotency_key": "wajib untuk dosis PRN"}}
	}
	slot, err := s.planSlot(ctx, a, o, in.Slot, now)
	if err != nil {
		return domain.Dose{}, err
	}
	if !in.IDChecked {
		return domain.Dose{}, domain.ErrIDCheckRequired
	}
	if !in.AllergyChecked {
		return domain.Dose{}, domain.ErrAllergyCheckReq
	}
	in.Note = strings.TrimSpace(in.Note)
	if len([]rune(in.Note)) > domain.MaxMedText {
		return domain.Dose{}, &domain.ValidationError{Fields: map[string]string{"checks.note": "terlalu panjang"}}
	}
	p, found, err := s.pharm.Product(ctx, a.FacilityID, o.ProductID)
	if err != nil {
		return domain.Dose{}, fmt.Errorf("product: %w", err)
	}
	group := ""
	if found {
		group = p.Group
	}
	adm = s.withAllergies(ctx, a, adm)
	if hit := domain.AllergyHit(adm.Allergies, o.Name, group); hit != "" {
		return domain.Dose{}, &domain.AllergyConflictError{Allergy: hit}
	}
	if !found || !p.Active {
		return domain.Dose{}, domain.ErrProductUnavailable
	}
	checker := ""
	if o.NeedsSecondCheck || p.Controlled {
		if checker, err = s.checkerName(ctx, a, in.CheckerID); err != nil {
			return domain.Dose{}, err
		}
	} else if in.CheckerID != "" && validID(in.CheckerID) && in.CheckerID != a.UserID { // an optional checker is recorded when valid
		if name, err := s.checkerName(ctx, a, in.CheckerID); err == nil {
			checker = name
		} else {
			in.CheckerID = ""
		}
	} else {
		in.CheckerID = ""
	}
	actor := actorOf(a)
	var bill domain.BillRef
	if p.Price > 0 {
		if bill, err = s.doseBill.Open(ctx, actor, adm); err != nil {
			return domain.Dose{}, err
		}
	}
	w := domain.DoseWrite{AdmissionID: admissionID, OrderID: o.ID, Slot: slot, Status: domain.StatusGiven, At: now.UTC().Truncate(time.Microsecond), ByID: a.UserID, By: by,
		CheckerID: in.CheckerID, Checker: checker, Note: in.Note, EventText: fmt.Sprintf("Given: %s (%s).", o.Name, slot.In(s.loc).Format("15:04"))}
	reason := "Ward dose"
	if in.Note != "" {
		reason = truncate("Ward dose: "+in.Note, 120)
	}
	dose, err := s.med.GiveDose(ctx, a.FacilityID, w, func(ctx context.Context, locked domain.MedOrder, doseID string) (domain.DoseGiven, error) {
		if err := locked.Blocked(now, s.loc); err != nil { // the order may have been stopped or held since it was read
			return domain.DoseGiven{}, err
		}
		witness := ""
		if p.Controlled {
			witness = in.CheckerID
		}
		allocs, err := s.pharm.Deduct(ctx, actor, domain.WardDeduct{ProductID: locked.ProductID, Name: locked.Name, Qty: locked.QtyPerDose, Ref: adm.Number, Reason: reason, WitnessID: witness})
		var short *domain.InsufficientStockError
		if errors.As(err, &short) {
			return domain.DoseGiven{}, &domain.InsufficientStockError{Have: short.Have, Unit: locked.Unit}
		}
		if err != nil {
			return domain.DoseGiven{}, err
		}
		g := domain.DoseGiven{Qty: locked.QtyPerDose, Allocations: allocs}
		if p.Price > 0 {
			label := truncate(fmt.Sprintf("Ward dose: %s %s x%d", locked.Name, locked.Strength, locked.QtyPerDose), 120)
			g.BillLineID, err = s.doseBill.Charge(ctx, actor, bill, domain.ChargeLine{Kind: "medicine", Label: strings.Join(strings.Fields(label), " "), Ref: adm.Number, Date: s.today(),
				SourceID: doseID, Amount: p.Price * int64(locked.QtyPerDose)})
			if err != nil {
				return domain.DoseGiven{}, err
			}
		}
		return g, nil
	})
	if err != nil {
		return domain.Dose{}, err
	}
	meta := map[string]any{"order_id": o.ID, "product_id": o.ProductID, "dose_id": dose.ID}
	if dose.BillLineID != "" {
		meta["bill_line_id"] = dose.BillLineID
	}
	if err := s.recAdm(ctx, a, "inpatient.dose.given", adm, meta); err != nil {
		return dose, err
	}
	return dose, nil
}

func truncate(v string, n int) string {
	r := []rune(v)
	if len(r) <= n {
		return v
	}
	return string(r[:n])
}

// checkerName validates the second checker of a dose: required, another member of the facility, a nurse, doctor or pharmacist.
func (s *Service) checkerName(ctx context.Context, a authctx.Principal, id string) (string, error) {
	if id == "" {
		return "", domain.ErrSecondCheckReq
	}
	if id == a.UserID {
		return "", domain.ErrCheckerSame
	}
	if !validID(id) {
		return "", domain.ErrWitnessInvalid
	}
	m, ok, err := s.staff.Member(ctx, a.FacilityID, id)
	if err != nil {
		return "", fmt.Errorf("checker: %w", err)
	}
	if !ok || !marChecker[m.Role] {
		return "", domain.ErrWitnessInvalid
	}
	return m.Name, nil
}

// NotGivenInput is POST /inpatient/admissions/{id}/doses/not-given.
type NotGivenInput struct {
	OrderID string
	Slot    *time.Time
	Reason  string
}

// RecordNotGiven is POST .../doses/not-given: the slot is recorded as held with the reason; no stock and no charge change.
func (s *Service) RecordNotGiven(ctx context.Context, a authctx.Principal, admissionID string, in NotGivenInput) (domain.Dose, error) {
	adm, by, err := s.medBedside(ctx, a, bedsideRoles, admissionID)
	if err != nil {
		return domain.Dose{}, err
	}
	o, err := s.medOrder(ctx, a, admissionID, in.OrderID)
	if err != nil {
		return domain.Dose{}, err
	}
	reason, err := medReason(in.Reason, true)
	if err != nil {
		return domain.Dose{}, err
	}
	if o.Freq == "prn" || in.Slot == nil {
		return domain.Dose{}, domain.ErrSlotNotPlanned
	}
	slot := in.Slot.UTC().Truncate(time.Microsecond)
	if !o.IsPlanned(slot, s.loc) {
		return domain.Dose{}, domain.ErrSlotNotPlanned
	}
	if _, found, err := s.med.GetDose(ctx, a.FacilityID, o.ID, slot); err != nil {
		return domain.Dose{}, err
	} else if found {
		return domain.Dose{}, domain.ErrDoseRecorded
	}
	now := s.now().UTC().Truncate(time.Microsecond)
	d, err := s.med.RecordNotGiven(ctx, a.FacilityID, domain.DoseWrite{AdmissionID: admissionID, OrderID: o.ID, Slot: slot, Status: domain.StatusHeld, At: now, ByID: a.UserID, By: by,
		Note: reason, EventText: fmt.Sprintf("Not given: %s (%s).", o.Name, slot.In(s.loc).Format("15:04"))})
	if err != nil {
		return domain.Dose{}, err
	}
	if err := s.recAdm(ctx, a, "inpatient.dose.not_given", adm, map[string]any{"order_id": o.ID, "product_id": o.ProductID, "dose_id": d.ID}); err != nil {
		return d, err
	}
	return d, nil
}

// DueRow is one running order of an active stay with its slots in the window.
type DueRow struct {
	Admission domain.DueAdmission
	Order     MedOrderView
	Slots     []SlotView
}

// DueSummary counts the board.
type DueSummary struct{ Soon, Late, GivenToday, HeldOrders int }

// DueBoard is GET /inpatient/medicines-due.
type DueBoard struct {
	Summary DueSummary
	Rows    []DueRow
}

// MedicinesDue is GET /inpatient/medicines-due: every running order of the admitted stays that has slots on the date (in the shift, when
// given), by bed then medicine. A held order stays on the board with its slots marked order_held; an order with no slot in the window
// (including a prn order) is left out. The date is a local day; the night shift is 21:00-06:59 of that same local day's clock.
func (s *Service) MedicinesDue(ctx context.Context, a authctx.Principal, date, shift, ward string) (DueBoard, error) {
	if s.med == nil {
		return DueBoard{}, errors.New("medication is not configured")
	}
	if err := s.admGate(ctx, a, marDueRoles); err != nil {
		return DueBoard{}, err
	}
	date, from, to, err := s.dayWindow(date)
	if err != nil {
		return DueBoard{}, err
	}
	f := map[string]string{}
	if shift != "" && !domain.ValidShift(shift) {
		f["shift"] = "harus morning, afternoon atau night"
	}
	if ward != "" && ward != "A" && ward != "B" && ward != "C" {
		f["ward"] = "harus A, B atau C"
	}
	if len(f) > 0 {
		return DueBoard{}, &domain.ValidationError{Fields: f}
	}
	due, err := s.med.Due(ctx, a.FacilityID, ward, from, to)
	if err != nil {
		return DueBoard{}, err
	}
	now := s.now()
	board := DueBoard{Rows: []DueRow{}}
	for _, d := range due {
		if !d.Order.Running(now, s.loc) {
			continue
		}
		for _, dose := range d.Doses {
			if dose.Status == domain.StatusGiven {
				board.Summary.GivenToday++
			}
		}
		var slots []SlotView
		for _, sl := range d.Order.PlannedSlots(date, s.loc) {
			if shift != "" && domain.ShiftOf(sl.In(s.loc).Hour()) != shift {
				continue
			}
			state := domain.SlotState(sl, now, doseAt(d.Doses, d.Order.ID, sl), d.Order.Held != nil)
			switch state {
			case domain.StateSoon:
				board.Summary.Soon++
			case domain.StateLate:
				board.Summary.Late++
			}
			slots = append(slots, SlotView{Slot: sl, Local: s.local(sl), State: state})
		}
		if d.Order.Held != nil {
			board.Summary.HeldOrders++
		}
		if len(slots) == 0 && d.Order.Held == nil {
			continue
		}
		board.Rows = append(board.Rows, DueRow{Admission: d.Admission, Order: s.orderView(d.Order), Slots: slots})
	}
	if err := s.rec(ctx, a, "inpatient.medicines_due", "medication_order", "", map[string]any{"count": len(board.Rows)}); err != nil {
		return DueBoard{}, err
	}
	return board, nil
}
