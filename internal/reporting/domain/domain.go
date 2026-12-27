// Package domain holds the reporting module's types and ports (#53): SATUSEHAT readiness and the FHIR bundle, the monthly visit
// report and the standards evidence counts. Everything here is read-only; nothing is sent to an outside system.
package domain

import (
	"context"
	"errors"
	"regexp"
	"time"
)

// Errors.
var (
	ErrForbidden = errors.New("forbidden")
	ErrBadCursor = errors.New("bad cursor")
	ErrTooMany   = errors.New("too many visits in the range")
)

// ValidationError lists invalid fields (field name -> reason).
type ValidationError struct{ Fields map[string]string }

func (e *ValidationError) Error() string { return "validation failed" }

var nikRe = regexp.MustCompile(`^[0-9]{16}$`)

// ValidNIK reports whether s is a 16-digit NIK.
func ValidNIK(s string) bool { return nikRe.MatchString(s) }

// IsBaby reports whether a person born on birth is under 12 months old on the given day: the registration form does not ask for a
// baby's NIK, so a baby without one is not counted as missing.
func IsBaby(birth, today time.Time) bool { return birth.AddDate(1, 0, 0).After(today) }

// AgeYears is the completed years on the given day.
func AgeYears(birth, today time.Time) int {
	y := today.Year() - birth.Year()
	if today.Month() < birth.Month() || (today.Month() == birth.Month() && today.Day() < birth.Day()) {
		y--
	}
	if y < 0 {
		return 0
	}
	return y
}

// Missing is a patient without a NIK who should have one.
type Missing struct {
	PatientID, Name string
	AgeYears        int
}

// Readiness is the NIK coverage of the active patients.
type Readiness struct {
	Total, WithNIK, BabiesWithoutNIK, MissingCount int
	Missing                                        []Missing
	Next                                           string
}

// FHIRPatient is a patient with a NIK in the export.
type FHIRPatient struct {
	ID, NIK, Name, Sex, BirthDate string
}

// FHIRVisit is a finished visit of a patient with a NIK.
type FHIRVisit struct {
	ID, PatientID string
	Start         time.Time
	End           *time.Time
	Diagnoses     []FHIRDiagnosis
}

// FHIRDiagnosis is an ICD-10 coded diagnosis of a visit.
type FHIRDiagnosis struct{ ID, Code string }

// FHIRData is what the bundle is built from.
type FHIRData struct {
	Patients        []FHIRPatient
	Visits          []FHIRVisit
	SkippedPatients int
}

// FHIRDose is one dose given to a patient with a NIK in the immunization export. Free text (reaction notes, the vaccinator's name)
// is not part of it.
type FHIRDose struct {
	ID, PatientID string
	Code, Custom  string // schedule code, or "custom" with the vaccine name in Custom
	Date          string // YYYY-MM-DD the dose was given
	BatchNo       string
	Expiry        string // YYYY-MM-DD or ""
	Site          string
}

// FHIRImmunizationData is what the immunization bundle is built from.
type FHIRImmunizationData struct {
	Patients        []FHIRPatient
	Doses           []FHIRDose
	SkippedPatients int
}

// VisitRow counts completed visits of one doctor and payer.
type VisitRow struct {
	DoctorID, Doctor, Payer string
	Visits                  int
}

// Payers in display order.
var Payers = []string{"BPJS", "Private", "Unknown"}

// Evidence is the counts shown beside the manual ticks of the standards page.
type Evidence struct {
	VaccineDoses, FamilyPlanningRecords, PregnancyRecords int
	Incidents, OpenIncidents, HandHygieneAudits           int
	PatientsWithNIK, Patients                             int
}

// MaxVisits caps one FHIR bundle.
const MaxVisits = 5000

// Store reads the report data. Read-only; every query filters by facility_id.
type Store interface {
	// Timezone is the facility's IANA zone ("" when unknown).
	Timezone(ctx context.Context, facilityID string) (string, error)
	Readiness(ctx context.Context, facilityID string, today time.Time, limit int, cursor string) (Readiness, error)
	// FHIR returns finished visits in [from, to) of patients with a NIK, their diagnoses with a code, and how many patients were
	// left out for lack of a NIK. ErrTooMany when more than MaxVisits visits match.
	FHIR(ctx context.Context, facilityID string, from, to time.Time) (FHIRData, error)
	// FHIRImmunizations returns the not voided doses given from the first date to the second (both included, YYYY-MM-DD) to patients
	// with a NIK, those patients, and how many patients were left out for lack of a NIK. ErrTooMany when more than MaxVisits doses match.
	FHIRImmunizations(ctx context.Context, facilityID, from, to string) (FHIRImmunizationData, error)
	// Visits counts completed visits in [from, to) by doctor and payer.
	Visits(ctx context.Context, facilityID string, from, to time.Time) ([]VisitRow, error)
	Evidence(ctx context.Context, facilityID string) (Evidence, error)
}
