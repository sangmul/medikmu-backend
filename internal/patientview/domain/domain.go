// Package domain holds the patientview module (#30): the patient app's read-only views of the clinical data clinics
// create (records, vitals, lab results). It owns no clinical table; it composes the records, labs, patients and
// appointments modules through the ports below, always for one linked (facility, patient) pair at a time, and labels
// every row with its facility. Data of facility X is never shown through a link to facility Y.
package domain

import (
	"context"
	"errors"
	"time"
)

// Limits.
const (
	DefaultVitalsLimit  = 50
	DefaultListLimit    = 20
	MaxLimit            = 100
	HistoryOnRecordPage = 5
	DocumentsOnRecord   = 10
	// feedCap bounds how many rows one facility is asked for while pages are merged across facilities.
	FeedCap = 300
)

// Errors. The HTTP layer maps them.
var (
	ErrFamilyMemberNotFound = errors.New("family member not found")
	ErrLabResultNotFound    = errors.New("lab result not found")
	ErrLabResultNotReleased = errors.New("lab result not released")
	ErrPDFNotReady          = errors.New("pdf not ready")
	ErrForbidden            = errors.New("forbidden")
)

// ValidationError lists invalid fields (field name -> reason).
type ValidationError struct{ Fields map[string]string }

func (e *ValidationError) Error() string { return "validation failed" }

// Link is one facility record of a family member.
type Link struct {
	PatientID    string
	FacilityID   string
	FacilityName string
	Timezone     string
}

// Member is a family member of the caller with the records they are linked to.
type Member struct {
	ID    string
	Name  string
	Links []Link
}

// Members is the access rule: ErrFamilyMemberNotFound for a member the user does not own, no links for an unlinked one.
type Members interface {
	Member(ctx context.Context, userID, memberID string) (Member, error)
	// All lists every family member of the user with their links (to find a lab result by id).
	All(ctx context.Context, userID string) ([]Member, error)
}

// Profile is what a facility's patient record says about allergies and conditions.
type Profile struct {
	Allergies  []string
	Conditions []string
}

// VitalSet is the vitals measured at one visit.
type VitalSet struct {
	ID         string // the visit id
	MeasuredAt time.Time
	WeightKg   float64
	HeightCm   *float64
	TempC      *float64
	HRBpm      *int
	SpO2Pct    *int
	BPSys      *int
	BPDia      *int
}

// Visit is a completed visit as the patient sees it: no diagnosis, no notes.
type Visit struct {
	ID         string
	Reason     string
	StartsAt   time.Time
	DoctorName string
}

// LabItem is one analyte value. The server computes the flag.
type LabItem struct {
	Code    string
	Name    string
	Value   float64
	Unit    string
	RefMin  float64
	RefMax  float64
	Decimal int
}

// LabResult is a lab result as the patient sees it.
type LabResult struct {
	ID             string
	Title          string
	CollectedAt    *time.Time
	ReportedAt     *time.Time
	Laboratory     string // the outside lab, or the facility's own
	Cancelled      bool
	Reviewed       bool
	ReviewedAt     *time.Time
	ReviewerID     string
	ReviewerName   string
	Interpretation string
	Items          []LabItem
	External       bool
}

// Chart reads the patient record of one facility (patients, records and appointments modules). None of these methods
// authorize or audit: this module resolved the link and audits the read.
type Chart interface {
	Profile(ctx context.Context, facilityID, patientID string) (Profile, error)
	// Vitals returns the newest vitals sets, at most limit; From and To are facility-local days.
	Vitals(ctx context.Context, facilityID, patientID, from, to string, limit int) ([]VitalSet, error)
	// Visits returns completed visits, newest first.
	Visits(ctx context.Context, facilityID, patientID string, from, to time.Time, limit int) ([]Visit, error)
}

// Labs reads the lab results of one facility (labs module). Results lists the reviewed ones, newest first.
type Labs interface {
	Results(ctx context.Context, facilityID, patientID, from, to string, limit int) ([]LabResult, error)
	// Result returns one result of the patient, reviewed or not (ErrLabResultNotFound otherwise).
	Result(ctx context.Context, facilityID, patientID, id string) (LabResult, error)
}

// Views remembers which lab results an account opened.
type Views interface {
	Viewed(ctx context.Context, userID string, ids []string) (map[string]bool, error)
	MarkViewed(ctx context.Context, userID, id string, at time.Time) error
}
