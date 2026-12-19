// Package domain holds the radiology types (#68): the exam catalogue, orders and the rules that need no database.
package domain

import (
	"context"
	"errors"
	"strings"
	"time"
)

// Roles carried in the access token.
const (
	RoleAdmin  = "admin"
	RoleDoctor = "doctor"
	RoleNurse  = "nurse"
	RoleStaff  = "staff"
)

// Order statuses.
const (
	StatusOrdered   = "ordered"
	StatusScheduled = "scheduled"
	StatusWaiting   = "waiting_for_report"
	StatusReported  = "reported"
)

// Modalities.
const (
	Xray       = "xray"
	Ultrasound = "ultrasound"
)

// Errors.
var (
	ErrForbidden         = errors.New("forbidden")
	ErrExamNotFound      = errors.New("exam not found")
	ErrOrderNotFound     = errors.New("order not found")
	ErrPatientRequired   = errors.New("patient required")
	ErrPregnancyOverride = errors.New("pregnancy override required")
	ErrDuplicateExam     = errors.New("duplicate exam")
	ErrNotAdmitted       = errors.New("not admitted")
	ErrAdmissionNotFound = errors.New("admission not found")
	ErrPatientNotFound   = errors.New("patient not found")
	ErrAlreadyTaken      = errors.New("already taken")
	ErrBillClosed        = errors.New("bill closed")
	ErrBadTransition     = errors.New("invalid status transition")
	ErrAlreadyReported   = errors.New("already reported")
	ErrImageNotTaken     = errors.New("image not taken")
	ErrReportTooShort    = errors.New("report too short")
	ErrCriticalPhone     = errors.New("critical finding needs who was told")
	ErrInvalidCursor     = errors.New("invalid cursor")
)

// ValidationError lists the fields that failed.
type ValidationError struct{ Fields map[string]string }

func (e *ValidationError) Error() string { return "validation failed" }

// Exam is one catalogue entry. The prices are a sample catalogue, not the facility tariff list.
type Exam struct {
	Code, Label, Modality string
	Price                 int64
}

// Exams is the catalogue in display order.
var Exams = []Exam{
	{"chest_xray", "Chest X-ray", Xray, 180000},
	{"abdominal_xray", "Abdominal X-ray", Xray, 200000},
	{"abdominal_us", "Abdominal ultrasound", Ultrasound, 250000},
	{"obstetric_us", "Obstetric ultrasound", Ultrasound, 250000},
	{"wound_us", "Wound ultrasound", Ultrasound, 200000},
}

// ExamByCode finds an exam.
func ExamByCode(code string) (Exam, bool) {
	for _, e := range Exams {
		if e.Code == code {
			return e, true
		}
	}
	return Exam{}, false
}

// Limits.
const (
	MinReason      = 3
	MinReport      = 10
	MinPhoned      = 3
	MinOverride    = 3
	MaxText        = 2000
	MaxReportChart = 140
)

// Order is a radiology order.
type Order struct {
	ID                string
	AdmissionID       string
	PatientID         string
	PatientName       string
	Bed               string
	ExamCode, Exam    string
	Modality          string
	Reason            string
	OrderedByID       string
	OrderedBy         string
	OrderedAt         time.Time
	ScheduledAt       *time.Time
	Status            string
	Pregnant          bool
	PregnancyOverride string
	TakenAt           *time.Time
	SentAt            *time.Time
	Report            *Report
}

// Report is the radiologist's finding.
type Report struct {
	Text, By string
	At       time.Time
	Critical bool
	PhonedTo string
}

// NewOrder is an order to insert.
type NewOrder struct {
	AdmissionID, PatientID, PatientName, Bed string
	Exam                                     Exam
	Reason                                   string
	OrderedByID, OrderedBy                   string
	OrderedAt                                time.Time
	ScheduledAt                              *time.Time
	Status                                   string
	Pregnant                                 bool
	PregnancyOverride                        string
}

// Filter selects orders.
type Filter struct {
	Status, AdmissionID, Modality, Q string
	Date                             string // local date
	Limit                            int
	Cursor                           string
}

// Summary is the radiology board of the day.
type Summary struct {
	Today, Done, Scheduled, Waiting, ReportedToday, CriticalToday int
	AvgReportMinutes                                              int
	LongestWaiting                                                *Longest
}

// Longest is the order waiting for a report the longest.
type Longest struct {
	ID      string
	Minutes int
}

// Store persists orders. Every method filters by facility.
type Store interface {
	Create(ctx context.Context, facilityID string, n NewOrder) (Order, error)
	Get(ctx context.Context, facilityID, id string) (Order, error)
	List(ctx context.Context, facilityID string, f Filter, loc *time.Location) ([]Order, string, error)
	Summary(ctx context.Context, facilityID string, now time.Time, loc *time.Location) (Summary, error)
	Take(ctx context.Context, facilityID, id string, now time.Time) (Order, error)
	Resend(ctx context.Context, facilityID, id string, now time.Time) (Order, error)
	Report(ctx context.Context, facilityID, id string, r Report) (Order, error)
}

// Stay is the slice of an admission radiology needs.
type Stay struct {
	ID, Number string
	PatientID  string
	Name       string
	Bed        string
	Active     bool
}

// Stays reads and bills admissions (adapter over the inpatient service).
type Stays interface {
	Stay(ctx context.Context, facilityID, id string) (Stay, error)
	// Charge adds a line once per source on the stay's bill. A paid bill answers ErrBillClosed.
	Charge(ctx context.Context, actor Actor, stayID string, line Charge) error
	Note(ctx context.Context, facilityID, stayID, by, text string) error
}

// Actor is who acts.
type Actor struct{ UserID, FacilityID, Role string }

// Charge is a line to bill.
type Charge struct {
	Label    string
	Amount   int64
	Kind     string
	SourceID string
}

// Staff looks up facility members.
type Staff interface {
	Name(ctx context.Context, facilityID, userID string) (string, bool, error)
}

// Patients reads a registered patient's name (the read is audited by the patients module).
type Patients interface {
	Name(ctx context.Context, a Actor, patientID string) (string, error)
}

// ChartLine is the timeline text for a report: the start of the text, with the critical mark.
func ChartLine(exam, text string, critical bool) string {
	t := strings.Join(strings.Fields(text), " ")
	if r := []rune(t); len(r) > MaxReportChart {
		t = string(r[:MaxReportChart]) + "..."
	}
	s := exam + " reported: " + t
	if critical {
		s += " (critical finding, phoned)"
	}
	return s
}
