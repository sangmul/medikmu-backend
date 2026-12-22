// Package domain holds the emergency room types and rules (#70): the triage scale, the triage hint computed from the readings,
// the case state machine and the ports. No HTTP and no SQL.
package domain

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Roles.
const (
	RoleAdmin  = "admin"
	RoleDoctor = "doctor"
	RoleNurse  = "nurse"
	RoleStaff  = "staff"
)

// Case statuses.
const (
	Waiting     = "waiting"
	InTreatment = "in_treatment"
	Observation = "observation"
	Discharged  = "discharged"
	Referred    = "referred"
)

// ActiveStatuses are the cases still in the department; the default list filter.
var ActiveStatuses = []string{Waiting, InTreatment, Observation}

// Closed reports whether a status is final: a closed case is never reopened.
func Closed(status string) bool { return status == Discharged || status == Referred }

// ValidStatus reports whether s is a case status.
func ValidStatus(s string) bool {
	switch s {
	case Waiting, InTreatment, Observation, Discharged, Referred:
		return true
	}
	return false
}

// Arrival kinds.
var Arrivals = []string{"walk_in", "ambulance", "referred_by_another_facility", "brought_by_police"}

// ValidArrival reports whether s is an arrival kind.
func ValidArrival(s string) bool {
	for _, a := range Arrivals {
		if a == s {
			return true
		}
	}
	return false
}

// ArrivalLabel is the readable form of an arrival kind (notes and the register).
func ArrivalLabel(a string) string {
	switch a {
	case "walk_in":
		return "Walk-in"
	case "ambulance":
		return "Ambulance"
	case "referred_by_another_facility":
		return "Referred by another facility"
	case "brought_by_police":
		return "Brought by police"
	}
	return a
}

// Sexes.
const SexUnknown = "unknown"

// ValidSex reports whether s is F, M or unknown.
func ValidSex(s string) bool { return s == "F" || s == "M" || s == SexUnknown }

// Level is a row of the triage scale.
type Level struct {
	Level         int
	Label, Colour string
	TargetMinutes int
}

// Scale is the 5-level triage scale with the target waiting time in minutes.
var Scale = []Level{
	{1, "Resuscitation", "red", 0},
	{2, "Emergent", "orange", 10},
	{3, "Urgent", "yellow", 30},
	{4, "Less urgent", "green", 60},
	{5, "Non-urgent", "blue", 120},
}

// ValidLevel reports whether n is on the scale.
func ValidLevel(n int) bool { return n >= 1 && n <= len(Scale) }

// LevelLabel returns the label of a level.
func LevelLabel(n int) string {
	if !ValidLevel(n) {
		return ""
	}
	return Scale[n-1].Label
}

// Target is the target number of minutes before a patient of the level is seen.
func Target(n int) int {
	if !ValidLevel(n) {
		return 0
	}
	return Scale[n-1].TargetMinutes
}

// WaitedMinutes is the whole minutes a case has waited: until it was seen, or until now while it still waits.
func WaitedMinutes(arrived time.Time, seen *time.Time, now time.Time) int {
	end := now
	if seen != nil {
		end = *seen
	}
	if end.Before(arrived) {
		return 0
	}
	return int(end.Sub(arrived) / time.Minute)
}

// OverTarget is true for a waiting case that has waited longer than the target of its level. Exactly on the target is not over.
func OverTarget(status string, level, waited int) bool {
	return status == Waiting && waited > Target(level)
}

// Reading is a set of vital signs; a nil field was not measured.
type Reading struct {
	At                time.Time
	By                string
	Temp              *float64
	HR, RR, SpO2      *int
	BPSys, BPDia, GCS *int
	Note              string
}

// Empty is true when nothing was measured and there is no note.
func (r Reading) Empty() bool {
	return r.Temp == nil && r.HR == nil && r.RR == nil && r.SpO2 == nil && r.BPSys == nil && r.BPDia == nil && r.GCS == nil && strings.TrimSpace(r.Note) == ""
}

// HasValues is true when at least one number was measured.
func (r Reading) HasValues() bool {
	return r.Temp != nil || r.HR != nil || r.RR != nil || r.SpO2 != nil || r.BPSys != nil || r.BPDia != nil || r.GCS != nil
}

// Hint is the triage level the readings call for.
type Hint struct {
	Level int
	Why   string
}

// HintFor computes the triage hint from a reading. The checks run in this order and the first match wins; nil means no hint.
func HintFor(r Reading) *Hint {
	switch {
	case r.GCS != nil && *r.GCS <= 8:
		return &Hint{1, "Consciousness very low (GCS 8 or less)"}
	case r.SpO2 != nil && *r.SpO2 < 90:
		return &Hint{1, "Oxygen under 90%"}
	case r.BPSys != nil && *r.BPSys < 80:
		return &Hint{1, "Systolic pressure under 80"}
	case r.GCS != nil && *r.GCS <= 12:
		return &Hint{2, "Consciousness reduced (GCS 12 or less)"}
	case r.SpO2 != nil && *r.SpO2 < 94:
		return &Hint{2, "Oxygen under 94%"}
	case r.BPSys != nil && *r.BPSys < 90:
		return &Hint{2, "Systolic pressure under 90"}
	case r.HR != nil && (*r.HR > 130 || *r.HR < 40):
		return &Hint{2, "Heart rate outside 40 to 130"}
	case r.RR != nil && *r.RR > 30:
		return &Hint{2, "Breathing rate over 30"}
	case r.Temp != nil && *r.Temp >= 39.5:
		return &Hint{3, "Temperature 39.5 or higher"}
	}
	return nil
}

// TooLow is true when the chosen level is more than one level below (less urgent than) the hint.
func TooLow(chosen int, h *Hint) bool { return h != nil && chosen > h.Level+1 }

// ValidationError lists the fields that failed.
type ValidationError struct{ Fields map[string]string }

func (e *ValidationError) Error() string { return "validation failed" }

// TriageTooLowError carries the hint that the chosen level ignored.
type TriageTooLowError struct{ Hint Hint }

func (e *TriageTooLowError) Error() string {
	return fmt.Sprintf("triage too low: hint level %d", e.Hint.Level)
}

// WorryingError is returned when a discharge is tried while the last reading still calls for a triage level.
type WorryingError struct{ Hint Hint }

func (e *WorryingError) Error() string { return "readings worrying" }

// Errors.
var (
	ErrForbidden       = errors.New("emergency: forbidden")
	ErrCaseNotFound    = errors.New("emergency: case not found")
	ErrPatientNotFound = errors.New("emergency: patient not found")
	ErrAlreadyLinked   = errors.New("emergency: case already linked")
	ErrBadTransition   = errors.New("emergency: invalid status transition")
	ErrCaseClosed      = errors.New("emergency: case closed")
	ErrSameLevel       = errors.New("emergency: same level")
	ErrBedNotFound     = errors.New("emergency: bed not found")
	ErrBedOccupied     = errors.New("emergency: bed occupied")
	ErrNotSeen         = errors.New("emergency: not seen yet")
	ErrNoReadings      = errors.New("emergency: no readings")
	ErrBPIncomplete    = errors.New("emergency: blood pressure incomplete")
	ErrNameRequired    = errors.New("emergency: name required")
	ErrComplaint       = errors.New("emergency: complaint required")
	ErrTextRequired    = errors.New("emergency: text required")
	ErrDestination     = errors.New("emergency: destination required")
	ErrTransport       = errors.New("emergency: transport required")
	ErrInvalidCursor   = errors.New("emergency: invalid cursor")
)

// CheckReading validates the numbers of a reading. A blood pressure needs both numbers with the systolic above the diastolic.
func CheckReading(r Reading) error {
	f := map[string]string{}
	rng := func(name string, v *int, lo, hi int) {
		if v != nil && (*v < lo || *v > hi) {
			f[name] = fmt.Sprintf("antara %d dan %d", lo, hi)
		}
	}
	rng("spo2", r.SpO2, 30, 100)
	rng("gcs", r.GCS, 3, 15)
	rng("hr", r.HR, 1, 300)
	rng("rr", r.RR, 1, 100)
	if r.Temp != nil && (*r.Temp < 25 || *r.Temp > 45) {
		f["temp"] = "antara 25 dan 45"
	}
	if (r.BPSys == nil) != (r.BPDia == nil) {
		return ErrBPIncomplete
	}
	if r.BPSys != nil {
		rng("bp_sys", r.BPSys, 20, 300)
		rng("bp_dia", r.BPDia, 10, 250)
		if _, bad := f["bp_sys"]; !bad && *r.BPSys <= *r.BPDia {
			f["bp_sys"] = "harus lebih besar dari bp_dia"
		}
	}
	if len(f) > 0 {
		return &ValidationError{Fields: f}
	}
	return nil
}

// Note is one line of the case log.
type Note struct {
	At   time.Time
	By   string
	Text string
}

// Outcome is how a case was closed.
type Outcome struct {
	Kind, Text, Destination, Transport string
}

// Case is a patient in the emergency room.
type Case struct {
	ID, Number         string
	PatientID          string
	Name, Age, Sex     string
	ArrivedAt          time.Time
	Arrival, Complaint string
	Triage             int
	Status             string
	SeenAt             *time.Time
	AttendedBy         string
	Bed                string
	ObsStartedAt       *time.Time
	ReviewAt           *time.Time
	ClosedAt           *time.Time
	Outcome            *Outcome
	Readings           []Reading
	Notes              []Note
}

// Row is a case in a list.
type Row struct {
	ID, Number, Name, Age string
	Triage                int
	Status                string
	ArrivedAt             time.Time
	SeenAt                *time.Time
	Complaint             string
}

// Ahead is a still-waiting case that is more urgent than the one just taken in.
type Ahead struct {
	ID, Number string
	Triage     int
}

// Bed is an observation bed and the case in it.
type Bed struct{ Name, CaseID string }

// NewCase is a registration.
type NewCase struct {
	PatientID, Name, Age, Sex string
	Arrival, Complaint        string
	Triage                    int
	First                     *Reading
	By, ByName                string
	Now                       time.Time
	Year                      int
}

// Ident is the identity copied from a patient record.
type Ident struct{ PatientID, Name, Age, Sex string }

// CloseRecord is a discharge or a referral.
type CloseRecord struct {
	Kind, Text, Destination, Transport string
	ByName                             string
	Now                                time.Time
}

// ListFilter narrows the case list.
type ListFilter struct {
	Statuses []string
	From, To *time.Time // arrival window
	Triage   int
	Q        string
	Limit    int
	Cursor   string
}

// Summary is the day's numbers.
type Summary struct {
	Arrived, Waiting, InTreatment, Observing, Closed, Referred int
	AvgWaitMinutes                                             *int
	ByLevel                                                    map[int]int
}

// ExportRow is a line of the register.
type ExportRow struct {
	Case      Case
	Medicines string
}

// Store persists cases. Every method filters by facility; a foreign id is ErrCaseNotFound. Methods that change a case lock its row,
// check the status in the same transaction and append to the notes, so two racing requests cannot both win.
type Store interface {
	Register(ctx context.Context, facilityID string, n NewCase) (Case, error)
	Get(ctx context.Context, facilityID, id string) (Case, error)
	List(ctx context.Context, facilityID string, f ListFilter) ([]Row, string, error)
	Queue(ctx context.Context, facilityID string) ([]Row, error)
	Beds(ctx context.Context, facilityID string) ([]Bed, error)
	LinkPatient(ctx context.Context, facilityID, id string, p Ident, by string, now time.Time) (Case, error)
	StartTreatment(ctx context.Context, facilityID, id, userID, byName string, now time.Time) (Case, []Ahead, error)
	AddReading(ctx context.Context, facilityID, id string, r Reading) (Reading, int, error)
	AddNote(ctx context.Context, facilityID, id string, n Note) (Note, error)
	ChangeTriage(ctx context.Context, facilityID, id string, level int, reason, by string, now time.Time) (Case, error)
	StartObservation(ctx context.Context, facilityID, id, bed string, reviewIn int, by string, now time.Time) (Case, error)
	ScheduleReview(ctx context.Context, facilityID, id string, in int, by string, now time.Time) (Case, error)
	Close(ctx context.Context, facilityID, id string, c CloseRecord) (Case, error)
	Summary(ctx context.Context, facilityID string, from, to time.Time) (Summary, error)
	Export(ctx context.Context, facilityID string, from, to time.Time) ([]ExportRow, error)
}

// Snapshot is the identity of a registered patient.
type Snapshot struct{ PatientID, Name, Age, Sex string }

// Patients reads a registered patient of the facility (adapter over patients; it records the patient read).
type Patients interface {
	Snapshot(ctx context.Context, facilityID, userID, role, patientID string) (Snapshot, error)
}

// Staff names a member of the facility for the notes.
type Staff interface {
	Name(ctx context.Context, facilityID, userID string) (string, error)
}

// Jakarta is the zone every ER date and clock time is shown in.
func Jakarta() *time.Location {
	loc, err := time.LoadLocation("Asia/Jakarta")
	if err != nil {
		return time.FixedZone("WIB", 7*3600)
	}
	return loc
}
