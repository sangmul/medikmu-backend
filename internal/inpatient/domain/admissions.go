package domain

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Admission errors.
var (
	ErrAdmissionNotFound = errors.New("admission not found")
	ErrPatientNotFound   = errors.New("patient not found")
	ErrNotAdmitted       = errors.New("not admitted")
	ErrNotEnabled        = errors.New("inpatient not enabled")
	ErrNoBeds            = errors.New("no beds configured")
	ErrNoDutyDoctor      = errors.New("no duty doctor")
	ErrBedCleaning       = errors.New("bed cleaning")
	ErrBedOutOfService   = errors.New("bed out of service")
	ErrAllBedsInUse      = errors.New("all beds in use")
	ErrAlreadyAdmitted   = errors.New("already admitted")
	ErrSameBed           = errors.New("same bed")
	ErrOrderNotFound     = errors.New("order not found")
	ErrOrderClosed       = errors.New("order closed")
	ErrRoundNotFound     = errors.New("round not found")
	ErrRoundSigned       = errors.New("round signed")
	ErrRoundNotSigned    = errors.New("round not signed")
	ErrNoReadings        = errors.New("no readings")
	ErrInvalidCursor     = errors.New("invalid cursor")
)

// BedOccupiedError carries the number of the admission that holds the bed.
type BedOccupiedError struct{ Admission string }

func (e *BedOccupiedError) Error() string { return "bed occupied by " + e.Admission }

// RoundIncompleteError names the first SOAP field that is too short.
type RoundIncompleteError struct{ Field string }

func (e *RoundIncompleteError) Error() string { return "round incomplete: " + e.Field }

// Admission sources.
const (
	SourceOutpatient = "outpatient_visit"
	SourceEmergency  = "emergency_room"
	SourceReferral   = "referred_by_another_facility"
	SourceDirect     = "direct"
)

// ValidSource reports whether s is an admission source.
func ValidSource(s string) bool {
	switch s {
	case SourceOutpatient, SourceEmergency, SourceReferral, SourceDirect:
		return true
	}
	return false
}

// Admission statuses.
const (
	Admitted   = "admitted"
	Discharged = "discharged"
)

// Move is one bed transfer.
type Move struct {
	From, To, Reason string
	At               time.Time
	By               string
}

// Admission is an inpatient stay.
type Admission struct {
	ID, Number     string
	PatientID      string // empty for an unregistered patient
	Name, Age, Sex string
	AdmittedAt     time.Time
	Source         string
	SourceRef      string
	Diagnosis      string
	DoctorID       string
	DoctorName     string
	BedID          string
	BedName        string
	BedWard        string
	Status         string
	DischargedAt   *time.Time
	DischargeNote  string
	DischargeToday bool
	EatingWalking  bool
	SEP            string
	BPJSPackage    *int64
	AdmittedByID   string
	AdmittedBy     string
	ChargedDays    int
	BPJS           bool
	Moves          []Move
	Allergies      []string
}

// Vital is one set of readings. A nil pointer is a reading that was not taken.
type Vital struct {
	ID     string
	At     time.Time
	ByID   string
	ByName string
	Temp   *float64
	HR     *int
	RR     *int
	SpO2   *int
	BPSys  *int
	BPDia  *int
	GCS    *int
	Note   string
}

// VitalInput is a reading to record.
type VitalInput struct {
	Temp                            *float64
	HR, RR, SpO2, BPSys, BPDia, GCS *int
	Note                            string
}

// Empty reports whether no reading was entered.
func (v VitalInput) Empty() bool {
	return v.Temp == nil && v.HR == nil && v.RR == nil && v.SpO2 == nil && v.BPSys == nil && v.BPDia == nil && v.GCS == nil
}

func inRange(n *int, lo, hi int) bool { return n == nil || (*n >= lo && *n <= hi) }

// Validate returns the invalid fields (empty when fine). Bounds: temp 30-43, spo2 30-100, hr 20-250, rr 4-80, gcs 3-15; the blood
// pressure comes as a pair with systolic above diastolic.
func (v VitalInput) Validate() map[string]string {
	f := map[string]string{}
	if v.Temp != nil && (*v.Temp < 30 || *v.Temp > 43) {
		f["temp"] = "harus 30-43"
	}
	if !inRange(v.SpO2, 30, 100) {
		f["spo2"] = "harus 30-100"
	}
	if !inRange(v.HR, 20, 250) {
		f["hr"] = "harus 20-250"
	}
	if !inRange(v.RR, 4, 80) {
		f["rr"] = "harus 4-80"
	}
	if !inRange(v.GCS, 3, 15) {
		f["gcs"] = "harus 3-15"
	}
	if (v.BPSys == nil) != (v.BPDia == nil) {
		f["bp_sys"] = "tekanan darah harus diisi sistolik dan diastolik"
	} else if v.BPSys != nil && (*v.BPSys <= *v.BPDia || *v.BPDia < 20 || *v.BPSys > 300) {
		f["bp_sys"] = "sistolik harus lebih besar dari diastolik"
	}
	return f
}

// EventText is the timeline line of a reading, e.g. "Vitals taken: temperature 38.4, oxygen 96%, pulse 112, BP 100/60."
func (v VitalInput) EventText() string {
	var parts []string
	if v.Temp != nil {
		parts = append(parts, fmt.Sprintf("temperature %.1f", *v.Temp))
	}
	if v.SpO2 != nil {
		parts = append(parts, fmt.Sprintf("oxygen %d%%", *v.SpO2))
	}
	if v.HR != nil {
		parts = append(parts, fmt.Sprintf("pulse %d", *v.HR))
	}
	if v.RR != nil {
		parts = append(parts, fmt.Sprintf("breathing %d", *v.RR))
	}
	if v.BPSys != nil {
		parts = append(parts, fmt.Sprintf("BP %d/%d", *v.BPSys, *v.BPDia))
	}
	if v.GCS != nil {
		parts = append(parts, fmt.Sprintf("GCS %d", *v.GCS))
	}
	out := "Vitals taken: "
	for i, p := range parts {
		if i > 0 {
			out += ", "
		}
		out += p
	}
	return out + "."
}

// Event is one line of the timeline.
type Event struct {
	At   time.Time
	By   string
	Text string
}

// Order kinds.
const (
	OrderInvestigation = "investigation"
	OrderDiet          = "diet"
	OrderOxygen        = "oxygen"
	OrderNursing       = "nursing"
	OrderOther         = "other"
)

// ValidOrderKind reports whether k is an order kind.
func ValidOrderKind(k string) bool {
	switch k {
	case OrderInvestigation, OrderDiet, OrderOxygen, OrderNursing, OrderOther:
		return true
	}
	return false
}

// Order is a non-medication order.
type Order struct {
	ID, Kind, Label, Detail string
	At                      time.Time
	By                      string
	DoneAt                  *time.Time
	DoneBy, Result          string
	StoppedAt               *time.Time
	StoppedBy               string
}

// Round order codes and their labels.
var RoundOrders = map[string]string{
	"discharge_today":     "Discharge today",
	"book_control_visit":  "Book a control visit",
	"repeat_cbc_tomorrow": "Repeat complete blood count tomorrow",
	"refer_to_hospital":   "Refer to a hospital",
}

// Addendum is a note added to a signed round.
type Addendum struct {
	At   time.Time
	By   string
	Text string
}

// Round is the doctor's daily visit as a SOAP note.
type Round struct {
	ID         string
	Date       string
	Day        int
	StartedAt  time.Time
	By         string
	S, O, A, P string
	Orders     []string
	Status     string
	SignedAt   *time.Time
	Addenda    []Addendum
}

// RoundInput is the body of a save or sign.
type RoundInput struct {
	S, O, A, P string
	Orders     []string
}

// Validate checks the order codes.
func (r RoundInput) Validate() map[string]string {
	f := map[string]string{}
	for _, o := range r.Orders {
		if _, ok := RoundOrders[o]; !ok {
			f["orders"] = "kode tidak dikenal: " + o
		}
	}
	return f
}

// Incomplete returns the first of s, o, a, p shorter than three characters, or "".
func (r RoundInput) Incomplete() string {
	for _, f := range []struct{ k, v string }{{"s", r.S}, {"o", r.O}, {"a", r.A}, {"p", r.P}} {
		if len([]rune(strings.TrimSpace(f.v))) < 3 {
			return f.k
		}
	}
	return ""
}

// Chart is everything recorded for one admission.
type Chart struct {
	Vitals []Vital
	Events []Event
	Rounds []Round
	Orders []Order
}

// Criterion is one fit-to-go-home check.
type Criterion struct {
	ID, Label, Note string
	Met, Manual     bool
}

// FeverFreeHours and OxygenMin are the discharge thresholds.
const (
	FeverTemp      = 37.8
	FeverFreeHours = 48
	OxygenMin      = 95 // the reading must be above it
)

// Criteria computes the fit-to-go-home checks from the vitals (oldest first) and the manual tick. loc formats the notes.
func Criteria(vitals []Vital, eatingWalking bool, now time.Time, loc *time.Location) []Criterion {
	stamp := func(t time.Time) string { return t.In(loc).Format("2006-01-02 15:04") }
	fever := Criterion{ID: "fever", Label: "Fever gone for 48 hours"}
	var lastFever *Vital
	var firstTemp, lastTemp *time.Time
	for i := range vitals {
		v := &vitals[i]
		if v.Temp == nil {
			continue
		}
		at := v.At
		if firstTemp == nil || at.Before(*firstTemp) {
			firstTemp = &at
		}
		if lastTemp == nil || at.After(*lastTemp) {
			lastTemp = &at
		}
		if *v.Temp >= FeverTemp && (lastFever == nil || v.At.After(lastFever.At)) {
			lastFever = v
		}
	}
	switch {
	case lastFever != nil:
		fever.Met = now.Sub(lastFever.At) >= FeverFreeHours*time.Hour
		fever.Note = fmt.Sprintf("Last fever %.1f at %s.", *lastFever.Temp, stamp(lastFever.At))
	case firstTemp == nil:
		fever.Note = "No temperature readings yet."
	default:
		fever.Met = lastTemp.Sub(*firstTemp) >= FeverFreeHours*time.Hour
		if fever.Met {
			fever.Note = "No fever in the readings."
		} else {
			fever.Note = "No fever so far, but the readings cover less than 48 hours."
		}
	}
	o2 := Criterion{ID: "o2", Label: "Oxygen above 95% without help"}
	var lastO2 *Vital
	for i := range vitals {
		if vitals[i].SpO2 != nil && (lastO2 == nil || vitals[i].At.After(lastO2.At)) {
			lastO2 = &vitals[i]
		}
	}
	if lastO2 == nil {
		o2.Note = "No oxygen readings yet."
	} else {
		o2.Met = *lastO2.SpO2 > OxygenMin
		o2.Note = fmt.Sprintf("%d%% at %s.", *lastO2.SpO2, lastO2.At.In(loc).Format("15:04"))
	}
	eat := Criterion{ID: "eat", Label: "Eating and walking", Manual: true, Met: eatingWalking}
	if eatingWalking {
		eat.Note = "Ticked on the chart."
	} else {
		eat.Note = "Tick this on the chart when it is true."
	}
	return []Criterion{fever, o2, eat}
}

// AdmitInput is POST /inpatient/admissions.
type AdmitInput struct {
	PatientID string
	Name      string
	Age       string
	Sex       string
	Source    string
	SourceRef string
	Diagnosis string
	DoctorID  string
	BedID     string
}

// Snapshot is the identity copied onto an admission.
type Snapshot struct {
	PatientID string
	Name      string
	Age       string
	Sex       string
	Allergies []string
	MRN       string
	BPJS      bool // the patient pays through BPJS
}

// AdmitRecord is what the store writes: the validated input with names resolved.
type AdmitRecord struct {
	Snapshot
	Source     string
	SourceRef  string
	Diagnosis  string
	DoctorID   string
	DoctorName string
	BedID      string
	ByID       string
	ByName     string
	Year       int
	BPJS       bool
	MaxActive  int // min(30, bed count)
	Now        time.Time
}

// Patch is PATCH /inpatient/admissions/{id}; nil fields are left alone.
type Patch struct {
	DoctorID           *string
	DoctorName         string
	Diagnosis          *string
	SEP                *string // set when SEPSet; empty clears it
	BPJSPackage        *int64  // set when PackageSet; nil clears it
	SEPSet, PackageSet bool
}

// ListFilter narrows the admissions list.
type ListFilter struct {
	Status    string
	PatientID string
	Ward      string
	Q         string
	From, To  *time.Time
	Limit     int
	Cursor    string
}

// StaffMember is a facility member as the inpatient module needs them.
type StaffMember struct {
	ID, Name, Role string
}

// Staff looks up facility members (adapter over facilities).
type Staff interface {
	Member(ctx context.Context, facilityID, userID string) (StaffMember, bool, error)
}

// Duty answers whether a doctor is on duty by the duty roster (adapter over the roster module).
type Duty interface {
	OnDuty(ctx context.Context, facilityID string, at time.Time) (bool, error)
}

// Patients reads a registered patient of the facility (adapter over patients; it records the patient read).
type Patients interface {
	Snapshot(ctx context.Context, facilityID, userID, role, patientID string) (Snapshot, error)
}

// AdmissionStore persists admissions and charts. Every method filters by facility. Methods that change a chart check, under a row
// lock, that the admission is still admitted (ErrNotAdmitted) and append to the timeline in the same transaction.
type AdmissionStore interface {
	DischargeStore
	SurgeryStore
	ReferralStore
	Admit(ctx context.Context, facilityID string, r AdmitRecord) (Admission, error)
	Get(ctx context.Context, facilityID, id string) (Admission, error)
	List(ctx context.Context, facilityID string, f ListFilter) ([]Admission, string, error)
	Transfer(ctx context.Context, facilityID, id, toBedID, reason, byID, byName string, now time.Time) (Admission, error)
	Update(ctx context.Context, facilityID, id string, p Patch) (Admission, error)
	Chart(ctx context.Context, facilityID, id string) (Chart, error)
	Vitals(ctx context.Context, facilityID, id string, limit int, cursor string) ([]Vital, string, error)
	AddVitals(ctx context.Context, facilityID, id, byID, byName string, in VitalInput, now time.Time) (Vital, error)
	AddNote(ctx context.Context, facilityID, id, byName, text string, now time.Time) (Event, error)
	AddOrder(ctx context.Context, facilityID, id, byID, byName string, kind, label, detail string, now time.Time) (Order, error)
	CompleteOrder(ctx context.Context, facilityID, id, orderID, byName, result string, now time.Time) (Order, error)
	StopOrder(ctx context.Context, facilityID, id, orderID, byName string, now time.Time) (Order, error)
	SaveRound(ctx context.Context, facilityID, id, byID, byName string, date string, day int, in RoundInput, now time.Time) (Round, error)
	SignRound(ctx context.Context, facilityID, id, byID, byName string, date string, day int, in RoundInput, now time.Time) (Round, error)
	AddAddendum(ctx context.Context, facilityID, id, roundID, byName, text string, now time.Time) (Addendum, error)
	SetEatingWalking(ctx context.Context, facilityID, id, byName string, on bool, now time.Time) error
	// Flow counts admissions and discharges per local date (zone tz) with the event in [from, to). Days without any are absent.
	Flow(ctx context.Context, facilityID string, from, to time.Time, tz string) ([]FlowDay, error)
}

// FlowDay is the number of admissions and discharges on one local date (YYYY-MM-DD).
type FlowDay struct {
	Date                 string
	Admitted, Discharged int
}
