// Package domain holds the documents module (#42): sick notes, health certificates, referral and follow-up letters. Anyone on the
// team prepares a draft; only a doctor signs (signing PIN) and issues it. Issuing gives a gap-free number and a verification code
// and locks the letter; an issued letter is voided or replaced by a corrected copy. Content is medical data: never logged.
package domain

import (
	"context"
	"errors"
	"time"
)

// Errors. Handlers map them to HTTP statuses.
var (
	ErrForbidden        = errors.New("forbidden")
	ErrNotFound         = errors.New("document not found")
	ErrPatientNotFound  = errors.New("patient not found")
	ErrVisitNotFound    = errors.New("visit not found")
	ErrLocked           = errors.New("document locked")
	ErrNotDraft         = errors.New("not a draft")
	ErrNotIssued        = errors.New("not issued")
	ErrInvalidPin       = errors.New("invalid signing pin")
	ErrPinNotSet        = errors.New("signing pin not set")
	ErrSigningDown      = errors.New("signing unavailable")
	ErrInvalidCursor    = errors.New("invalid cursor")
	ErrCodeCollision    = errors.New("verification code collision")
	ErrSupersededClosed = errors.New("replaced document is not issued")
)

// SigningLockedError means signing is locked after too many wrong PINs.
type SigningLockedError struct{ RetryAfter time.Duration }

func (e *SigningLockedError) Error() string { return "signing is locked" }

// ValidationError lists invalid fields; keys look like content.days.
type ValidationError struct {
	Fields map[string]string
	Code   string // overrides validation_failed
}

func (e *ValidationError) Error() string { return "validation failed" }

// Types and their number prefixes.
const (
	TypeSickLeave  = "sick_leave"
	TypeHealthCert = "health_cert"
	TypeReferral   = "referral"
	TypeControl    = "control"
)

// Prefixes maps a type to its number prefix.
var Prefixes = map[string]string{TypeSickLeave: "SKS", TypeHealthCert: "SKH", TypeReferral: "RUJ", TypeControl: "KTR"}

// ValidType reports whether t is a document type.
func ValidType(t string) bool { _, ok := Prefixes[t]; return ok }

// Statuses.
const (
	StatusDraft  = "draft"
	StatusIssued = "issued"
	StatusVoid   = "void"
)

// Roles.
const (
	RoleAdmin   = "admin"
	RoleDoctor  = "doctor"
	RoleNurse   = "nurse"
	RoleStaff   = "staff"
	RoleFinance = "finance"
)

// CanPrepare reports whether a role may create drafts.
func CanPrepare(role string) bool {
	return role == RoleAdmin || role == RoleDoctor || role == RoleNurse || role == RoleStaff
}

// CanRead reports whether a role may read documents.
func CanRead(role string) bool { return CanPrepare(role) || role == RoleFinance }

// Limits.
const (
	MaxText      = 2000
	DefaultLimit = 20
	MaxLimit     = 100
	DateLayout   = "2006-01-02"
	CodeLen      = 8
)

// Snapshot is the patient as it was when the draft was made.
type Snapshot struct {
	Name     string `json:"name"`
	MRN      string `json:"mrn"`
	DOB      string `json:"dob"`
	Age      string `json:"age"`
	Sex      string `json:"sex"`
	Guardian string `json:"guardian"`
}

// Credentials are the signer's registrations at issue time.
type Credentials struct {
	STRNumber string `json:"str_number"`
	SIPNumber string `json:"sip_number"`
}

// Billing is what issuing did to the visit's bill.
type Billing struct {
	Status string `json:"status"` // billed | skipped
	Reason string `json:"reason,omitempty"`
	BillID string `json:"bill_id,omitempty"`
	LineID string `json:"line_id,omitempty"`
	Amount int64  `json:"amount,omitempty"`
}

// Person is a user reference.
type Person struct{ ID, Name string }

// Document is a letter.
type Document struct {
	ID          string
	FacilityID  string
	Type        string
	Status      string
	Number      string
	Code        string
	PatientID   string
	Patient     Snapshot
	VisitID     string
	Content     []byte // JSON object of the type's content struct
	CreatedBy   Person
	CreatedAt   time.Time
	IssuedBy    Person
	IssuedAt    *time.Time
	SignedBy    string
	Credentials *Credentials
	VoidedBy    Person
	VoidedAt    *time.Time
	VoidReason  string
	Supersedes  string
	Billing     *Billing
	Appointment string
}

// ListFilter selects the register.
type ListFilter struct {
	Status, Type, PatientID, VisitID, Query string
	From, To                                string // local dates
	Limit                                   int
	Cursor                                  string
}

// Counts are the register's status counters.
type Counts struct{ Draft, Issued, Void int }

// IssueData is what the service decided for a document being issued.
type IssueData struct {
	By          Person
	SignedBy    string
	Credentials Credentials
	Now         time.Time
	Zone        *time.Location
}

// Store persists documents. Every method filters by facility.
type Store interface {
	Create(ctx context.Context, d Document) (Document, error)
	Get(ctx context.Context, facilityID, id string) (Document, error)
	List(ctx context.Context, facilityID string, f ListFilter) ([]Document, string, error)
	Counts(ctx context.Context, facilityID string, f ListFilter) (Counts, error)
	UpdateContent(ctx context.Context, facilityID, id string, content []byte) (Document, error)
	DeleteDraft(ctx context.Context, facilityID, id string) error
	// Issue locks the draft, numbers it, gives it a code and, when it replaces a document, voids that one: one transaction.
	Issue(ctx context.Context, facilityID, id string, in IssueData) (Document, error)
	Void(ctx context.Context, facilityID, id, by, reason string, now time.Time) (Document, error)
	SetBilling(ctx context.Context, facilityID, id string, b Billing) error
	SetAppointment(ctx context.Context, facilityID, id, appointmentID string) error
	// Verify finds an issued or void document by its public code (and the printed number when given). It has no facility: the code
	// is unique across the platform. ErrNotFound for anything else, with no way to tell the cases apart.
	Verify(ctx context.Context, code, number string) (Verification, error)
}

// Verification is the minimal public answer about a letter; it holds no medical content and no identifier.
type Verification struct {
	Type         string
	Number       string
	Status       string
	IssuedOn     string
	VoidedOn     string
	SignedBy     string
	FacilityName string
	PatientName  string
}

// VisitFacts is what documents need of a visit.
type VisitFacts struct{ ID, PatientID, DoctorUserID string }

// Visits is the port to the appointments module.
type Visits interface {
	Visit(ctx context.Context, facilityID, visitID string) (VisitFacts, error)
}

// Patients is the port to the patients module: the snapshot, asked as the caller (role and facility checks apply).
type Patients interface {
	Snapshot(ctx context.Context, facilityID, role, userID, patientID string) (Snapshot, error)
}

// Signer is the port to the signing PIN and tokens of the auth module.
type Signer interface {
	Authorize(ctx context.Context, userID, pin, token string) error
	// Credentials returns the signer's display name and registrations.
	Credentials(ctx context.Context, userID string) (name string, c Credentials, err error)
}

// Charge is one document fee to add to a visit's bill.
type Charge struct {
	VisitID, Label, Ref, DocumentID string
	Amount                          int64
}

// Fees is the port to billing's document fees and the visit's bill.
type Fees interface {
	DocumentFee(ctx context.Context, facilityID, docType string) (int64, error)
	// Charge adds the fee to the visit's open bill. skipReason is "bill_paid" or "no_bill" when nothing was added.
	Charge(ctx context.Context, facilityID string, c Charge) (billID, lineID, skipReason string, err error)
}

// FollowUp is a follow-up visit to book.
type FollowUp struct {
	DoctorID, PatientID, Date, Time, Reason string
}

// Appointments is the port that books the follow-up of a `control` letter.
type Appointments interface {
	BookFollowUp(ctx context.Context, facilityID string, f FollowUp) (appointmentID string, err error)
}
