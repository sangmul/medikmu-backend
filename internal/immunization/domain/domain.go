// Package domain holds the immunization module (#33): the national childhood schedule and its due/overdue rules, the doses
// staff record, and the ports the service needs. One backend serves the web Immunization page and the patient app's Buku KIA
// vaccines screen, so both agree on what is given, due and overdue.
package domain

import (
	"context"
	"errors"
	"time"
)

// CodeCustom is the code of a vaccine that is not on the schedule; its name is free text.
const CodeCustom = "custom"

// DueMaxAgeMonths is the age up to which the due list looks at a child (the patient app's due list uses the same).
const DueMaxAgeMonths = 24

// Staff roles.
const (
	roleAdmin  = "admin"
	roleDoctor = "doctor"
	roleNurse  = "nurse"
)

// CanRecord reports whether a staff role may read and record doses.
func CanRecord(role string) bool { return role == roleAdmin || role == roleDoctor || role == roleNurse }

// CanExport reports whether a staff role may export the register (doctor, admin: like the emergency register).
func CanExport(role string) bool { return role == roleAdmin || role == roleDoctor }

// Errors. Handlers map them to HTTP statuses.
var (
	ErrForbidden            = errors.New("forbidden")
	ErrPatientNotFound      = errors.New("patient not found")
	ErrDoseNotFound         = errors.New("dose not found")
	ErrDoseAlreadyGiven     = errors.New("dose already given")
	ErrAlreadyVoided        = errors.New("already voided")
	ErrVialExpired          = errors.New("vial expired")
	ErrDateBeforeBirth      = errors.New("date before birth")
	ErrConsentRequired      = errors.New("consent required")
	ErrBirthDateMissing     = errors.New("birth date missing")
	ErrFamilyMemberNotFound = errors.New("family member not found")
	ErrPDFNotReady          = errors.New("pdf not ready")
)

// BlockedError says why a dose cannot be given yet.
type BlockedError struct{ Reason string }

func (e *BlockedError) Error() string { return "dose blocked: " + e.Reason }

// ValidationError lists invalid fields (field name -> reason).
type ValidationError struct{ Fields map[string]string }

func (e *ValidationError) Error() string { return "validation failed" }

// Limits.
const (
	MaxBatchRunes      = 60
	MaxVaccinatorRunes = 80
	MaxCustomRunes     = 80
	MaxNoteRunes       = 300
	MinTextRunes       = 3
)

// Reaction severities (AEFI, KIPI).
var Severities = []string{"Mild", "Moderate", "Severe"}

// Reaction is an adverse event after a dose.
type Reaction struct{ Severity, Note string }

// Void records why a dose no longer counts. The row is kept.
type Void struct {
	At     time.Time
	By     string
	Reason string
}

// Record is one dose given.
type Record struct {
	ID         string
	FacilityID string
	PatientID  string
	Code       string
	Custom     string // free text when Code is custom
	Date       string // YYYY-MM-DD
	BatchNo    string
	Expiry     string // YYYY-MM-DD
	Site       string
	Vaccinator string
	Reaction   *Reaction
	ConsentID  string
	LotID      string
	Void       *Void
	CreatedBy  string
	CreatedAt  time.Time
	// FacilityName is filled for the patient app.
	FacilityName string
}

// Subject is the child a dose belongs to.
type Subject struct {
	ID        string
	Name      string
	BirthDate string // YYYY-MM-DD
}

// Patients is the consumer-side port to the patients module (an adapter in cmd/api).
type Patients interface {
	Subject(ctx context.Context, facilityID, patientID string) (Subject, error)
}

// Store persists doses. Every method is scoped to a facility.
type Store interface {
	// Create inserts the dose. ErrDoseAlreadyGiven when a scheduled dose is already recorded (not voided) for the patient.
	Create(ctx context.Context, r Record) (Record, error)
	// List returns the patient's doses of the facility, oldest first; voided ones only when includeVoided.
	List(ctx context.Context, facilityID, patientID string, includeVoided bool) ([]Record, error)
	Get(ctx context.Context, facilityID, id string) (Record, error)
	// Void marks it voided. ErrAlreadyVoided, ErrDoseNotFound.
	Void(ctx context.Context, facilityID, id, userID, reason string, at time.Time) (Record, error)
	// SetReaction stores the reaction of a non-voided dose. ErrDoseNotFound otherwise.
	SetReaction(ctx context.Context, facilityID, id string, r Reaction) (Record, error)
	// Children returns the facility's active patients born on or after bornOnOrAfter with their non-voided doses of the facility,
	// ordered by (lower(name), id), starting at that key (inclusive) when afterID is not empty, at most limit patients.
	Children(ctx context.Context, facilityID, bornOnOrAfter, afterName, afterID string, limit int) ([]Candidate, error)
	// Register returns the non-voided doses given from the first date to the second (both included) with the patient's identity, oldest first.
	Register(ctx context.Context, facilityID, from, to string) ([]RegisterRow, error)
}

// Candidate is a child with the doses recorded for them, the input of the due list.
type Candidate struct {
	PatientID, Name, BirthDate string
	SortKey                    string // lower(name), the key the cursor continues from
	Records                    []Record
}

// RegisterRow is one dose of the immunization register with who received it.
type RegisterRow struct {
	Record
	MRN, PatientName, BirthDate, Sex string
}

// Link is one facility record of a family member.
type Link struct {
	PatientID    string
	FacilityID   string
	FacilityName string
}

// Member is a family member of the caller with the records they are linked to.
type Member struct {
	ID        string
	Name      string
	BirthDate string
	Links     []Link
}

// Members is the access rule of the patient app. ErrFamilyMemberNotFound for a member the user does not own.
type Members interface {
	Member(ctx context.Context, userID, memberID string) (Member, error)
	All(ctx context.Context, userID string) ([]Member, error)
}
