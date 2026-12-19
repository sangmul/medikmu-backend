// Package domain holds the quality module's types, rules and ports: incident reports, hand hygiene rounds and the medical waste
// log. No HTTP or SQL here.
package domain

import (
	"context"
	"errors"
	"time"
)

// Incident types, categories and grades.
var (
	IncidentTypes      = []string{"KTD", "KTC", "KNC", "KPC", "Sentinel"}
	IncidentCategories = []string{"Medication", "Patient identification", "Fall", "Procedure or treatment", "Lab or specimen",
		"Documentation or consent", "Equipment", "Needle-stick or body-fluid exposure", "Other"}
	Grades        = []string{"blue", "green", "yellow", "red"}
	HygieneUnits  = []string{"Registration", "Consulting room", "Treatment room", "Emergency", "Laboratory", "Pharmacy", "Immunization", "Dental"}
	WasteCategory = []string{"infectious", "sharps", "pathological", "pharmaceutical", "chemical"}
)

// Contains reports whether list has v.
func Contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// Incident statuses.
const (
	StatusReported      = "reported"
	StatusInvestigating = "investigating"
	StatusClosed        = "closed"
	// Filter-only values.
	StatusOpen    = "open"
	StatusOverdue = "overdue"
)

// ReviewDays is how long after the incident date the review is due, by grade.
func ReviewDays(grade string) int {
	if grade == "yellow" || grade == "red" {
		return 45
	}
	return 7
}

// ReviewKind is the kind of review a grade needs.
func ReviewKind(grade string) string {
	if grade == "yellow" || grade == "red" {
		return "Root cause analysis"
	}
	return "Simple review"
}

// DueDate is the incident date (YYYY-MM-DD) plus the review days.
func DueDate(date, grade string) (string, error) {
	t, err := time.Parse("2006-01-02", date)
	if err != nil {
		return "", err
	}
	return t.AddDate(0, 0, ReviewDays(grade)).Format("2006-01-02"), nil
}

// Person is a user shown by name.
type Person struct{ ID, Name string }

// Incident is a patient-safety report. Dates are YYYY-MM-DD, Time is HH:MM or "".
type Incident struct {
	ID, FacilityID, Number                string
	Date, Time                            string
	ReportedAt                            time.Time
	ReportedBy                            Person
	Type, Category, Grade, Location       string
	PatientID, PatientName                string
	Description, ImmediateAction          string
	DueDate, Status                       string
	InvestigationStartedAt                *time.Time
	InvestigationBy                       string
	ClosedAt                              *time.Time
	ClosedBy, RootCause, CorrectiveAction string
}

// Overdue reports whether the review is open and past its due day.
func (i Incident) Overdue(today string) bool { return i.Status != StatusClosed && today > i.DueDate }

// HandHygieneAudit is one observation round.
type HandHygieneAudit struct {
	ID, FacilityID, Date, Unit, Observer string
	Observed, Compliant                  int
	Notes                                string
	RecordedAt                           time.Time
}

// Rate is the compliance percentage, rounded.
func Rate(compliant, observed int) int {
	if observed <= 0 {
		return 0
	}
	return (compliant*100 + observed/2) / observed
}

// HygieneTarget is the compliance target in percent.
const HygieneTarget = 85

// MonthRate is total compliant over total observed moments of a month.
type MonthRate struct {
	Month               string
	Observed, Compliant int
}

// WasteMaxDays is how long each category may be stored before it must be handed over.
var WasteMaxDays = map[string]int{"infectious": 2, "sharps": 2, "pathological": 2, "pharmaceutical": 90, "chemical": 90}

// Handover is the hand-over of waste to a licensed transporter.
type Handover struct {
	Date, Transporter, Manifest, By string
}

// WasteEntry is one logged amount of waste.
type WasteEntry struct {
	ID, FacilityID, Date, Category string
	KG                             float64
	StoredAt, RecordedBy           string
	RecordedAt                     time.Time
	Handover                       *Handover
}

// StorageDays is how many whole days the waste has been stored on the given day.
func (w WasteEntry) StorageDays(today string) int {
	a, err1 := time.Parse("2006-01-02", w.Date)
	b, err2 := time.Parse("2006-01-02", today)
	if err1 != nil || err2 != nil {
		return 0
	}
	return int(b.Sub(a).Hours() / 24)
}

// Overdue reports whether stored waste has passed its limit: the limit day itself is still fine.
func (w WasteEntry) Overdue(today string) bool {
	return w.Handover == nil && w.StorageDays(today) > WasteMaxDays[w.Category]
}

// Errors.
var (
	ErrForbidden            = errors.New("forbidden")
	ErrPatientNotFound      = errors.New("patient not found")
	ErrIncidentNotFound     = errors.New("incident not found")
	ErrReviewAlreadyStarted = errors.New("review already started")
	ErrReviewNotStarted     = errors.New("review not started")
	ErrAlreadyClosed        = errors.New("incident already closed")
	ErrEntryNotFound        = errors.New("waste entry not found")
	ErrAlreadyHandedOver    = errors.New("waste already handed over")
	ErrBeforeStorage        = errors.New("hand-over date is before the storage date")
	ErrBadCursor            = errors.New("bad cursor")
)

// ValidationError lists invalid fields (field name -> reason).
type ValidationError struct{ Fields map[string]string }

func (e *ValidationError) Error() string { return "validation failed" }

// Filters. Dates are YYYY-MM-DD; Today is the Asia/Jakarta day.
type (
	// IncidentFilter selects incidents; Status is ignored by the counts.
	IncidentFilter struct {
		Status, From, To, Type, Category, Grade, Query, Today, Cursor string
		Limit                                                         int
	}
	// HygieneFilter selects rounds.
	HygieneFilter struct {
		From, To, Unit, Cursor string
		Limit                  int
	}
	// WasteFilter selects entries.
	WasteFilter struct {
		Status, Category, From, To, Today, Cursor string
		Limit                                     int
	}
)

// IncidentCounts count incidents by status under the filters except Status.
type IncidentCounts struct{ Reported, Investigating, Closed, Overdue int }

// IncidentPage is a page of incidents.
type IncidentPage struct {
	Incidents []Incident
	Next      string
	Counts    IncidentCounts
}

// WastePage is a page of waste entries with the totals of what is still stored.
type WastePage struct {
	Entries      []WasteEntry
	Next         string
	StoredKG     float64
	OverdueCount int
}

// Store persists the quality data. Every query filters by facility_id.
type Store interface {
	// InsertIncident allocates the next INS-<year>-<seq> number of the facility in the same transaction.
	InsertIncident(ctx context.Context, in Incident) (Incident, error)
	IncidentByID(ctx context.Context, facilityID, id string) (Incident, error)
	ListIncidents(ctx context.Context, facilityID string, f IncidentFilter) (IncidentPage, error)
	// StartReview moves reported to investigating (ErrReviewAlreadyStarted otherwise).
	StartReview(ctx context.Context, facilityID, id, userID string, at time.Time) (Incident, error)
	// CloseIncident moves investigating to closed (ErrReviewNotStarted, ErrAlreadyClosed otherwise).
	CloseIncident(ctx context.Context, facilityID, id, userID, rootCause, corrective string, at time.Time) (Incident, error)
	// OpenIncidentCounts counts the not-closed and the overdue incidents of the facility.
	OpenIncidentCounts(ctx context.Context, facilityID, today string) (open, overdue int, err error)

	InsertHygiene(ctx context.Context, a HandHygieneAudit, userID string) (HandHygieneAudit, error)
	ListHygiene(ctx context.Context, facilityID string, f HygieneFilter) ([]HandHygieneAudit, string, error)
	HygieneMonth(ctx context.Context, facilityID, month, unit string) (MonthRate, error)

	InsertWaste(ctx context.Context, w WasteEntry, userID string) (WasteEntry, error)
	ListWaste(ctx context.Context, facilityID string, f WasteFilter) (WastePage, error)
	// HandOver adds the hand-over (ErrEntryNotFound, ErrAlreadyHandedOver, ErrBeforeStorage).
	HandOver(ctx context.Context, facilityID, id, userID string, h Handover) (WasteEntry, error)
	OverdueWasteCount(ctx context.Context, facilityID, today string) (int, error)
}

// Patients checks that a patient belongs to the facility (no data beyond that, so no audit row of its own).
type Patients interface {
	Exists(ctx context.Context, facilityID, patientID string) (bool, error)
}
