// Package domain holds the links module: which facility patient records a patient-app family member may read (#28).
//
// The access rule every patient-facing health endpoint shares:
//
//	A caller may read health data of patient P only if there is an active patient_links row joining a family member
//	owned by the caller to P. Everything else is 404, never 403.
//
// Resolver is that rule in one place.
package domain

import (
	"context"
	"errors"
	"time"
)

// Statuses and origins of a link.
const (
	StatusActive  = "active"
	StatusRevoked = "revoked"

	ViaCheckIn = "check_in"
	ViaClaim   = "claim"
)

// Verification methods of a claim.
const (
	MethodPhoneLast4 = "phone_last4"
	MethodNIKLast4   = "nik_last4"
	MethodClinicCode = "clinic_code"
)

// ConsentVersion is the version of the consent text the account accepted when linking.
const ConsentVersion = "link-v1"

// Claim limits per account.
const (
	MaxAttemptsPerHour = 5
	MaxAttemptsPerDay  = 20
	LockoutFailures    = 10 // failed verifications within LockoutWindow lock the account out
	LockoutWindow      = 24 * time.Hour
	CodeLifetime       = 7 * 24 * time.Hour
)

// Errors. The HTTP layer maps them; every claim mismatch is the single ErrLinkNotFound.
var (
	ErrLinkNotFound         = errors.New("link not found")
	ErrFamilyMemberNotFound = errors.New("family member not found")
	ErrPatientNotFound      = errors.New("patient not found")
	ErrAppointmentNotFound  = errors.New("appointment not found")
	ErrPatientAlreadyLinked = errors.New("patient already linked")
	ErrLinkExists           = errors.New("link exists")
	ErrConsentRequired      = errors.New("consent required")
	ErrForbidden            = errors.New("forbidden")
	ErrNoFamilyMember       = errors.New("appointment has no family member")
	ErrOtherPatient         = errors.New("appointment has another patient")
)

// RateLimitedError carries how long the caller must wait.
type RateLimitedError struct{ RetryAfter time.Duration }

func (e *RateLimitedError) Error() string { return "too many link attempts" }

// ValidationError lists invalid fields (field name -> reason).
type ValidationError struct{ Fields map[string]string }

func (e *ValidationError) Error() string { return "validation failed" }

// Link joins a family member to a facility patient record.
type Link struct {
	ID             string
	FamilyMemberID string
	PatientID      string
	FacilityID     string
	UserID         string
	Status         string
	CreatedVia     string
	ConsentAt      time.Time
	ConsentVersion string
	CreatedAt      time.Time
	RevokedAt      *time.Time
}

// View is a link with the facility and record it points at, as the patient app lists it.
type View struct {
	Link
	FacilityName    string
	FacilityAddress string
	FacilityZone    string // IANA time zone of the facility
	MRN             string
}

// PatientRef is a linked patient record: what other modules need to query that facility's data.
type PatientRef struct {
	PatientID  string
	FacilityID string
	MRN        string
}

// Candidate is the record a claim points at, with the facts a verification compares to.
type Candidate struct {
	PatientID  string
	FacilityID string
	MRN        string
	Phone      string
	NIK        string
}

// NewLink is the input of Store.CreateLink.
type NewLink struct {
	FamilyMemberID string
	PatientID      string
	UserID         string
	CreatedVia     string
	ConsentAt      time.Time
	// CodeHash, when set, is a clinic code consumed in the same transaction (ErrLinkNotFound if it is not valid).
	CodeHash []byte
}

// Store is the persistence port. Member-scoped methods take the owning user id and treat another account's member as
// not found.
type Store interface {
	// BeginAttempt records a claim attempt unless the account is over a limit (*RateLimitedError). It returns the id.
	BeginAttempt(ctx context.Context, userID string, now time.Time) (int64, error)
	// MarkVerified flags the attempt as a correct verification, which does not count towards the lockout.
	MarkVerified(ctx context.Context, attemptID int64) error
	// FindCandidate looks a record up by facility, MRN (case-insensitive) and birth date; ErrLinkNotFound if absent.
	FindCandidate(ctx context.Context, facilityID, mrn, birthDate string) (Candidate, error)
	// CreateLink inserts an active link. ErrPatientAlreadyLinked / ErrLinkExists on the unique indexes.
	CreateLink(ctx context.Context, in NewLink) (View, error)
	// Links lists the active links of a member the user owns (ErrFamilyMemberNotFound otherwise), newest first.
	Links(ctx context.Context, userID, memberID string) ([]View, error)
	// Revoke ends an active link of a member the user owns (ErrLinkNotFound otherwise).
	Revoke(ctx context.Context, userID, memberID, linkID string, now time.Time) (View, error)
	// RevokeByPatient ends the active link of a record at a facility, on the clinic's side (ErrLinkNotFound if none).
	RevokeByPatient(ctx context.Context, facilityID, patientID, byUserID string, now time.Time) (View, error)
	// ActivePatients is Resolver's query: ErrFamilyMemberNotFound for a member the user does not own, empty for none.
	ActivePatients(ctx context.Context, userID, memberID string) ([]PatientRef, error)
	// AccountOf returns the account and family member an active link of the record points to; found is false when the record has
	// no active link at the facility.
	AccountOf(ctx context.Context, facilityID, patientID string) (userID, memberID string, found bool, err error)
	// Linked reports whether the record has an active link.
	Linked(ctx context.Context, facilityID, patientID string) (bool, error)
	// CreateCode stores a clinic code hash for a record of the facility and retires the record's older unused codes.
	CreateCode(ctx context.Context, facilityID, patientID string, hash []byte, expiresAt time.Time, createdBy string, now time.Time) error
	// OwnsMember reports whether the member belongs to the user.
	OwnsMember(ctx context.Context, userID, memberID string) (bool, error)
}

// Resolver is the access rule. PatientsFor returns the active links of a member the user owns: an empty list (not an
// error) when there are none, ErrFamilyMemberNotFound when the user does not own the member.
type Resolver interface {
	PatientsFor(ctx context.Context, userID, familyMemberID string) ([]PatientRef, error)
}

// PatientInput is a new patient record created at check-in (the same fields as POST /patients).
type PatientInput struct {
	FullName, Sex, BirthDate, BirthPlace, NIK, GuardianName, GuardianRelation string
	Phone, Email, Address, PaymentType, BPJSNumber                            string
	Allergies, Conditions                                                     []string
	Notes                                                                     string
}

// Patients is the patients module as the links module needs it.
type Patients interface {
	// Exists reports whether the record belongs to the facility.
	Exists(ctx context.Context, facilityID, id string) (bool, error)
	// Create registers a patient at the caller's facility (consent is checked by the patients module too).
	// *ValidationError and ErrForbidden are returned as this package's errors.
	Create(ctx context.Context, who PrincipalRef, in PatientInput, consent bool) (string, error)
}

// PrincipalRef is the staff caller, as the Patients port needs it.
type PrincipalRef struct{ UserID, FacilityID, Role string }

// VisitFacts are the facts of an appointment the link-at-check-in needs.
type VisitFacts struct {
	ID             string
	FamilyMemberID string
	BookedByUserID string
	PatientID      string
}

// Appointments is the appointments module as the links module needs it.
type Appointments interface {
	// Facts returns the appointment of the facility, or ErrAppointmentNotFound.
	Facts(ctx context.Context, facilityID, id string) (VisitFacts, error)
	// SetPatient sets the appointment's patient (idempotent for the same patient; ErrOtherPatient for another).
	SetPatient(ctx context.Context, facilityID, id, patientID string) error
}
