package domain

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"
)

// Medication and administration record errors (Phase 5 #66). Handlers map them to HTTP statuses.
var (
	ErrMedProductNotFound = errors.New("medicine not in the stock")
	ErrDuplicateOrder     = errors.New("medicine already ordered")
	ErrOrderAlreadyStop   = errors.New("order already stopped")
	ErrOrderStopped       = errors.New("order stopped")
	ErrCourseFinished     = errors.New("course finished")
	ErrSlotRequired       = errors.New("slot required")
	ErrSlotNotPlanned     = errors.New("slot not planned")
	ErrDoseRecorded       = errors.New("dose already recorded")
	ErrIDCheckRequired    = errors.New("id check required")
	ErrAllergyCheckReq    = errors.New("allergy check required")
	ErrProductUnavailable = errors.New("product unavailable")
	ErrSecondCheckReq     = errors.New("second check required")
	ErrCheckerSame        = errors.New("checker same as giver")
	ErrWitnessInvalid     = errors.New("witness invalid")
	ErrPharmacyDown       = errors.New("pharmacy not configured")
)

// AllergyConflictError names the allergy the medicine matches.
type AllergyConflictError struct{ Allergy string }

func (e *AllergyConflictError) Error() string { return "allergy conflict: " + e.Allergy }

// OrderHeldError is a dose on a held order; Reason is the doctor's reason.
type OrderHeldError struct{ Reason string }

func (e *OrderHeldError) Error() string { return "order held" }

// InsufficientStockError is a dose the clinic pharmacy cannot cover: Have is the sellable quantity (expired and quarantined batches do not count).
type InsufficientStockError struct {
	Have int
	Unit string
}

func (e *InsufficientStockError) Error() string { return "insufficient stock" }

// Routes of administration.
var MedRoutes = []string{"by_mouth", "iv", "under_the_skin", "nebulizer", "inhaled", "other"}

// ValidRoute reports whether r is a route.
func ValidRoute(r string) bool {
	for _, x := range MedRoutes {
		if x == r {
			return true
		}
	}
	return false
}

// FreqTimes are the planned local clock times of each frequency. prn has none (given when needed).
var FreqTimes = map[string][]string{
	"qd":    {"08:00"},
	"bid":   {"08:00", "20:00"},
	"tid":   {"06:00", "14:00", "22:00"},
	"qid":   {"00:00", "06:00", "12:00", "18:00"},
	"night": {"21:00"},
	"prn":   {},
}

// FreqOrder lists the frequencies for labels.
var FreqOrder = []string{"qd", "bid", "tid", "qid", "night", "prn"}

// ValidFreq reports whether f is a frequency.
func ValidFreq(f string) bool { _, ok := FreqTimes[f]; return ok }

// Shifts of the ward day, local time: morning 07:00-13:59, afternoon 14:00-20:59, night 21:00-06:59.
const (
	ShiftMorning   = "morning"
	ShiftAfternoon = "afternoon"
	ShiftNight     = "night"
)

// ShiftOf is the shift a local hour belongs to.
func ShiftOf(hour int) string {
	switch {
	case hour >= 7 && hour < 14:
		return ShiftMorning
	case hour >= 14 && hour < 21:
		return ShiftAfternoon
	default:
		return ShiftNight
	}
}

// ValidShift reports whether s is a shift.
func ValidShift(s string) bool { return s == ShiftMorning || s == ShiftAfternoon || s == ShiftNight }

// Limits and thresholds.
const (
	MinQtyPerDose  = 1
	MaxQtyPerDose  = 20
	MaxCourseDays  = 30
	LateAfter      = 30 * time.Minute
	SoonWithin     = 60 * time.Minute
	MinMedReason   = 3
	MaxMedText     = 300
	StatusGiven    = "given"
	StatusHeld     = "held"
	StateLater     = "later"
	StateSoon      = "soon"
	StateLate      = "late"
	StateOrderHeld = "order_held"
)

// Mark is who did a step on an order and when.
type Mark struct {
	At     time.Time
	By     string
	Reason string
}

// MedOrder is a doctor's medication order for an admitted patient. Name, strength and unit are copied from the product when ordered.
type MedOrder struct {
	ID, AdmissionID, ProductID   string
	Name, Strength, Unit         string
	Route, Freq                  string
	QtyPerDose                   int
	Note                         string
	StartDate                    string // YYYY-MM-DD, the local day of the order
	Days                         *int   // nil for an ongoing order
	NeedsSecondCheck             bool
	OrderedByID, OrderedBy       string
	OrderedAt                    time.Time
	Stopped, Held                *Mark
	AdmissionNumber, PatientName string // set on the due board
}

// Times is the planned clock times of the order.
func (o MedOrder) Times() []string { return FreqTimes[o.Freq] }

func localDate(t time.Time, loc *time.Location) time.Time {
	l := t.In(loc)
	return time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, time.UTC)
}

// DayOfCourse is the day of the course at now: the day of the order is day 1, counted in local calendar days (never below 1).
func (o MedOrder) DayOfCourse(now time.Time, loc *time.Location) int {
	start, err := time.Parse("2006-01-02", o.StartDate)
	if err != nil {
		return 1
	}
	d := int(localDate(now, loc).Sub(start).Hours()/24) + 1
	if d < 1 {
		return 1
	}
	return d
}

// Finished reports that the days of the course have elapsed.
func (o MedOrder) Finished(now time.Time, loc *time.Location) bool {
	return o.Days != nil && o.DayOfCourse(now, loc) > *o.Days
}

// Running is an order that is not stopped and whose course has not finished. A held order is still running (the hold is its own state).
func (o MedOrder) Running(now time.Time, loc *time.Location) bool {
	return o.Stopped == nil && !o.Finished(now, loc)
}

// PlannedSlots returns the planned instants of the order on a local date (YYYY-MM-DD), empty for prn, before the order's day or after the
// last day of the course.
func (o MedOrder) PlannedSlots(date string, loc *time.Location) []time.Time {
	day, err := time.Parse("2006-01-02", date)
	if err != nil {
		return nil
	}
	start, err := time.Parse("2006-01-02", o.StartDate)
	if err != nil || day.Before(start) {
		return nil
	}
	if o.Days != nil && int(day.Sub(start).Hours()/24)+1 > *o.Days {
		return nil
	}
	out := []time.Time{}
	for _, hm := range FreqTimes[o.Freq] {
		t, err := time.ParseInLocation("2006-01-02 15:04", date+" "+hm, loc)
		if err != nil {
			continue
		}
		out = append(out, t.UTC())
	}
	return out
}

// IsPlanned reports whether slot is one of the order's planned instants on its own local date.
func (o MedOrder) IsPlanned(slot time.Time, loc *time.Location) bool {
	for _, p := range o.PlannedSlots(slot.In(loc).Format("2006-01-02"), loc) {
		if p.Equal(slot) {
			return true
		}
	}
	return false
}

// SlotState is the state of a planned slot: a recorded dose gives its status, otherwise a held order is order_held, a slot more than
// 30 minutes in the past is late, one up to 60 minutes ahead (or less than 30 minutes overdue) is soon, the rest is later.
func SlotState(slot, now time.Time, dose *Dose, orderHeld bool) string {
	switch {
	case dose != nil:
		return dose.Status
	case orderHeld:
		return StateOrderHeld
	case slot.Before(now.Add(-LateAfter)):
		return StateLate
	case !slot.After(now.Add(SoonWithin)):
		return StateSoon
	}
	return StateLater
}

// Blocked is the order's reason a dose cannot be recorded now: stopped, held (with the reason) or finished. nil when it can.
func (o MedOrder) Blocked(now time.Time, loc *time.Location) error {
	switch {
	case o.Stopped != nil:
		return ErrOrderStopped
	case o.Held != nil:
		return &OrderHeldError{Reason: o.Held.Reason}
	case o.Finished(now, loc):
		return ErrCourseFinished
	}
	return nil
}

var insulinRe = regexp.MustCompile(`(?i)insulin`)

// NeedsSecondCheck is true for an intravenous medicine, insulin and a controlled drug: another nurse or doctor verifies the dose.
func NeedsSecondCheck(route, name string, controlled bool) bool {
	return route == "iv" || controlled || insulinRe.MatchString(name)
}

// AllergyHit returns the first allergy that the medicine name or group contains (case-insensitive), or "".
func AllergyHit(allergies []string, name, group string) string {
	hay := strings.ToLower(name + " " + group)
	for _, a := range allergies {
		a = strings.TrimSpace(a)
		if len([]rune(a)) >= 2 && strings.Contains(hay, strings.ToLower(a)) {
			return a
		}
	}
	return ""
}

// MedOrderInput is POST .../medication-orders after validation.
type MedOrderInput struct {
	ProductID  string
	Route      string
	Freq       string
	QtyPerDose int
	Note       string
	Days       *int
}

// Validate returns the invalid fields.
func (m MedOrderInput) Validate(isID func(string) bool) map[string]string {
	f := map[string]string{}
	if !isID(m.ProductID) {
		f["product_id"] = "bukan UUID"
	}
	if !ValidRoute(m.Route) {
		f["route"] = "harus by_mouth, iv, under_the_skin, nebulizer, inhaled atau other"
	}
	if !ValidFreq(m.Freq) {
		f["freq"] = "harus qd, bid, tid, qid, night atau prn"
	}
	if m.QtyPerDose < MinQtyPerDose || m.QtyPerDose > MaxQtyPerDose {
		f["qty_per_dose"] = "bilangan bulat 1 sampai 20"
	}
	if m.Days != nil && (*m.Days < 1 || *m.Days > MaxCourseDays) {
		f["days"] = "bilangan bulat 1 sampai 30, atau kosong untuk terapi berkelanjutan"
	}
	if len([]rune(m.Note)) > MaxMedText {
		f["note"] = "terlalu panjang"
	}
	return f
}

// NewMedOrder is what the store writes.
type NewMedOrder struct {
	AdmissionID, ProductID string
	Name, Strength, Unit   string
	Route, Freq, Note      string
	QtyPerDose             int
	StartDate              string
	Days                   *int
	NeedsSecondCheck       bool
	ByID, ByName           string
	Now                    time.Time
}

// DoseAlloc is a quantity taken from one batch for a dose.
type DoseAlloc struct {
	BatchID, BatchNo, Expiry string
	Qty                      int
	UnitCost                 *int64
}

// Dose is a recorded administration (given) or a recorded reason why a slot was not given (held). It is immutable.
type Dose struct {
	ID, OrderID, AdmissionID string
	Slot                     time.Time
	Status                   string
	At                       time.Time
	ByID, By                 string
	CheckerID, Checker       string
	Note                     string
	Qty                      int
	Allocations              []DoseAlloc
	BillLineID               string
}

// DoseWrite is a dose to record.
type DoseWrite struct {
	AdmissionID, OrderID string
	Slot                 time.Time
	Status               string
	At                   time.Time
	ByID, By             string
	CheckerID, Checker   string
	Note                 string
	EventText            string
}

// DoseGiven is what the pharmacy and billing steps of a given dose produced inside the transaction.
type DoseGiven struct {
	Qty         int
	Allocations []DoseAlloc
	BillLineID  string
}

// DueAdmission is the stay a due row belongs to.
type DueAdmission struct{ ID, Number, PatientName, Bed string }

// DueOrder is a live order of an admitted patient with the doses recorded in the window.
type DueOrder struct {
	Admission DueAdmission
	Order     MedOrder
	Doses     []Dose
}

// MedStore persists medication orders and doses. Every method filters by facility; methods that change a chart check, under a row lock,
// that the admission is still admitted (ErrNotAdmitted) and append to the timeline in the same transaction.
type MedStore interface {
	CreateMedOrder(ctx context.Context, facilityID string, n NewMedOrder) (MedOrder, error)
	MedOrder(ctx context.Context, facilityID, admissionID, orderID string) (MedOrder, error)
	MedOrders(ctx context.Context, facilityID, admissionID string, includeStopped bool) ([]MedOrder, error)
	StopMedOrder(ctx context.Context, facilityID, admissionID, orderID, byID, byName, reason string, now time.Time) (MedOrder, error)
	// HoldMedOrder holds the order (reason set) or releases it (reason empty).
	HoldMedOrder(ctx context.Context, facilityID, admissionID, orderID, byID, byName, reason string, now time.Time) (MedOrder, error)
	// Doses lists the doses of the orders of an admission with a slot in [from, to).
	Doses(ctx context.Context, facilityID, admissionID string, from, to time.Time) ([]Dose, error)
	// GetDose returns the dose recorded for the slot of an order.
	GetDose(ctx context.Context, facilityID, orderID string, slot time.Time) (Dose, bool, error)
	// GiveDose locks the admission and the order, runs hook inside the transaction (stock and billing join it through the context) and
	// writes the dose, its allocations and the timeline event. A hook error rolls everything back; a second dose for the slot is ErrDoseRecorded.
	GiveDose(ctx context.Context, facilityID string, w DoseWrite, hook func(ctx context.Context, o MedOrder, doseID string) (DoseGiven, error)) (Dose, error)
	// RecordNotGiven writes a held dose (no stock, no bill).
	RecordNotGiven(ctx context.Context, facilityID string, w DoseWrite) (Dose, error)
	// Due lists the live orders of the admitted stays (optionally one ward) with the doses whose slot is in [from, to).
	Due(ctx context.Context, facilityID, ward string, from, to time.Time) ([]DueOrder, error)
}

// MedProduct is a catalogue product of the clinic pharmacy as the ward needs it.
type MedProduct struct {
	ID, Name, Strength, Group, Unit string
	Price                           int64
	Controlled, Active              bool
}

// WardDeduct is a stock deduction for one dose.
type WardDeduct struct {
	ProductID, Name, Ref, Reason, WitnessID string
	Qty                                     int
}

// Pharmacy is the port to the clinic pharmacy (adapter over the pharmacy service). Only a clinic's or hospital's own stock serves a ward.
type Pharmacy interface {
	// Product returns the product (ok false when the facility has none with that id).
	Product(ctx context.Context, facilityID, id string) (MedProduct, bool, error)
	// Deduct takes the stock FEFO. It joins the transaction the context carries. A shortage is an *InsufficientStockError (Unit left empty).
	Deduct(ctx context.Context, a Actor, d WardDeduct) ([]DoseAlloc, error)
}

// BillRef is the open bill of a stay.
type BillRef struct {
	ID   string
	BPJS bool
}

// DoseBilling is the port to billing for ward doses: the bill is opened before the transaction, the line joins it.
type DoseBilling interface {
	// Open returns the stay's bill, opening it when needed. ErrBillClosed when it is paid. It uses its own connection.
	Open(ctx context.Context, a Actor, adm Admission) (BillRef, error)
	// Charge adds the line (once per source id) inside the transaction the context carries and returns the line id. ErrBillClosed when paid.
	Charge(ctx context.Context, a Actor, bill BillRef, line ChargeLine) (string, error)
}
