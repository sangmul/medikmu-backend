// Package domain holds the records module's types, errors and ports: the clinical records of a patient, kept per
// facility. Phase 2 #16 adds visit vitals and ICD-10 diagnoses; visit notes and the chart summary (#17), sketches
// (#18), ECG (#19) and the patient-app reads (#30) extend this module by adding files next to these and methods to
// the service, reusing Visits, Patients and the audit conventions below. No HTTP or SQL here.
package domain

import (
	"context"
	"errors"
	"time"
)

// Roles are the strings carried in the access token. Kept local so this module does not import auth.
const (
	roleAdmin  = "admin"
	roleDoctor = "doctor"
	roleNurse  = "nurse"
	roleStaff  = "staff"
)

// Role rules. Notes (#17, see CanUseNotes) are doctor only; vitals are clinical data shared by the care team.

// CanWriteVitals reports whether a role may measure a patient (the front desk cannot).
func CanWriteVitals(role string) bool { return role == roleNurse || role == roleDoctor }

// CanReadVisitVitals reports whether a role may read the vitals of one visit.
func CanReadVisitVitals(role string) bool {
	return role == roleNurse || role == roleDoctor || role == roleAdmin
}

// CanReadPatientVitals reports whether a role may read a patient's vitals history.
func CanReadPatientVitals(role string) bool { return role == roleNurse || role == roleDoctor }

// CanWriteDiagnoses reports whether a role may add, change or remove diagnoses.
func CanWriteDiagnoses(role string) bool { return role == roleDoctor }

// CanReadDiagnoses reports whether a role may list a patient's diagnoses.
func CanReadDiagnoses(role string) bool {
	return role == roleDoctor || role == roleNurse || role == roleAdmin
}

// CanSearchCatalog reports whether a role may use the ICD-10 catalog (any staff role).
func CanSearchCatalog(role string) bool {
	return role == roleDoctor || role == roleNurse || role == roleAdmin || role == roleStaff
}

// Person is a user shown by name (who measured, who added a diagnosis).
type Person struct {
	ID       string
	FullName string
}

// Limits.
const (
	DefaultVitalsLimit    = 20
	MaxVitalsLimit        = 200
	DefaultDiagnosesLimit = 20
	MaxDiagnosesLimit     = 100
	DefaultIcd10Limit     = 8
	MaxIcd10Limit         = 50
	MinIcd10Query         = 2
	MaxQueryRunes         = 100
	MaxTitleRunes         = 200
	MaxNoteRunes          = 1000
	MaxReasonRunes        = 200
)

// Sentinel errors. A row of another facility is indistinguishable from a missing one (ErrNotFound).
var (
	ErrNotFound         = errors.New("not found")
	ErrForbidden        = errors.New("forbidden")
	ErrVisitClosed      = errors.New("visit is closed")
	ErrVisitNoPatient   = errors.New("visit has no registered patient")
	ErrPrimaryExists    = errors.New("visit already has a primary diagnosis")
	ErrUnknownIcd10     = errors.New("code is not in the ICD-10 catalog")
	ErrInvalidPageToken = errors.New("invalid cursor")
)

// ValidationError lists invalid fields (field name -> reason).
type ValidationError struct{ Fields map[string]string }

func (e *ValidationError) Error() string { return "validation failed" }

// Cursor is a keyset position: records are listed newest first by (At, ID).
type Cursor struct {
	At time.Time
	ID string
}

// VisitRef is what the records module needs to know about a visit (an appointment of the appointments module).
type VisitRef struct {
	ID        string
	PatientID string // empty until the patient is registered at check-in
	Status    string
	Date      string // facility-local day, YYYY-MM-DD
}

// Closed reports whether the visit no longer accepts clinical changes: finished, cancelled or a no-show.
func (v VisitRef) Closed() bool {
	return v.Status == "done" || v.Status == "cancelled" || v.Status == "no_show"
}

// Visits is the consumer-side port to the appointments module (an adapter in cmd/api). It returns ErrNotFound for a
// visit of another facility.
type Visits interface {
	Visit(ctx context.Context, facilityID, id string) (VisitRef, error)
	// LocalDate returns the facility-local calendar day (YYYY-MM-DD) of t: "today" for defaults such as `since`.
	LocalDate(ctx context.Context, facilityID string, t time.Time) (string, error)
	// OpenVisit returns the visit the patient is in right now (checked in, not done), or nil.
	OpenVisit(ctx context.Context, facilityID, patientID string) (*OpenVisit, error)
	// Complete moves the visit to done on behalf of the signing doctor. A visit that is already done is not an error.
	Complete(ctx context.Context, facilityID, doctorID, visitID string) error
}

// Patients is the consumer-side port to the patients module (an adapter in cmd/api): does the patient belong to the
// facility.
type Patients interface {
	Exists(ctx context.Context, facilityID, id string) (bool, error)
	// Profile returns the patient projection of the chart header (ErrNotFound for another facility). It does not audit:
	// the records service audits its own read.
	Profile(ctx context.Context, facilityID, id string) (PatientProfile, error)
}
