// Package domain holds the prescriptions module's types, errors and ports: the prescription document and its lifecycle
// up to "sent" (Phase 2 #22). Later issues extend the module in place: #23 safety checks and the formulary plug in
// through SafetyChecker (and add files next to these), #24 the pharmacy hand-off adds the pharmacy statuses and columns
// and a Pharmacies directory, #31 the patient-app reads add `...ForSelf` service methods. No HTTP or SQL here.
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
)

// CanWrite reports whether a role may write prescriptions (create, edit, delete, sign): doctors only.
func CanWrite(role string) bool { return role == roleDoctor }

// CanRead reports whether a role may read and list prescriptions. Nurses and pharmacists get no access here (a
// pharmacist reads only what is sent to the pharmacy, through the pharmacy endpoints of #24).
func CanRead(role string) bool { return role == roleDoctor || role == roleAdmin }

// CanVoid reports whether a role may void a signed prescription: the author, or an admin.
func CanVoid(role string) bool { return role == roleDoctor || role == roleAdmin }

// CanReadMedications reports whether a role may read the current medicines of a patient.
func CanReadMedications(role string) bool { return role == roleDoctor }

// CanCheck reports whether a role may run the live safety check, read the formulary, templates and frequent medicines:
// doctors only (they are the prescribers).
func CanCheck(role string) bool { return role == roleDoctor }

// CanReadAgents reports whether a role may read the compound agents and forms: the prescriber and the pharmacist who
// mixes the compound.
func CanReadAgents(role string) bool { return role == roleDoctor || role == "pharmacist" }

// Statuses (snake_case of the web's RxStatus).
const (
	StatusDraft            = "draft"
	StatusSigned           = "signed"
	StatusSentToPharmacy   = "sent_to_pharmacy"
	StatusPreparing        = "preparing"
	StatusReadyForPickup   = "ready_for_pickup"
	StatusReturnedToDoctor = "returned_to_doctor"
	StatusCollected        = "collected"
	StatusVoid             = "void"
)

// Statuses lists every status.
var Statuses = []string{StatusDraft, StatusSigned, StatusSentToPharmacy, StatusPreparing, StatusReadyForPickup,
	StatusReturnedToDoctor, StatusCollected, StatusVoid}

// Other enumerations.
const (
	WeightMeasured  = "measured"
	WeightEstimated = "estimated"
	WeightManual    = "manual"

	DestPaper    = "paper"
	DestPharmacy = "pharmacy"

	FormPowderPackets = "powder_packets"
	FormCapsules      = "capsules"
	FormSyrupMix      = "syrup_mix"
	FormOintment      = "ointment_or_cream"

	LevelStop    = "stop"
	LevelWarning = "warning"

	BadgeNew      = "new"
	BadgeActive   = "active"
	BadgeAsNeeded = "as_needed"
)

// WeightSources, DestKinds and CompoundForms are the accepted values of the matching fields.
var (
	WeightSources = []string{WeightMeasured, WeightEstimated, WeightManual}
	DestKinds     = []string{DestPaper, DestPharmacy}
	CompoundForms = []string{FormPowderPackets, FormCapsules, FormSyrupMix, FormOintment}
)

// Limits.
const (
	MaxItems             = 20
	MaxIngredients       = 12
	MaxNameRunes         = 120
	MaxStrengthRunes     = 80
	MaxDoseRunes         = 80
	MaxFrequencyRunes    = 120
	MaxDurationRunes     = 80
	MaxQuantityRunes     = 80
	MaxInstructionRunes  = 500
	MaxIngredientRunes   = 80
	MaxVoidReasonRunes   = 200
	MinWeightKg          = 0.3
	MaxWeightKg          = 400.0
	MaxQuantityCount     = 10000
	MaxAmount            = 1_000_000.0
	DefaultListLimit     = 20
	MaxListLimit         = 100
	MedicationDays       = 90 // how far back current medicines look
	NewBadgeDays         = 7  // a medicine signed within this many days is "new"
	MaxMedicationRows    = 200
	maxChartMedicineRows = 30
)

// ChartMedicines is how many medicines the chart summary shows.
const ChartMedicines = maxChartMedicineRows

// Sentinel errors. A row of another facility is indistinguishable from a missing one (ErrNotFound).
var (
	ErrNotFound         = errors.New("not found")
	ErrForbidden        = errors.New("forbidden")
	ErrSigned           = errors.New("prescription is signed")         // only a draft can be edited, deleted or signed
	ErrNotSigned        = errors.New("prescription is not signed")     // void needs a signed prescription
	ErrCollected        = errors.New("prescription was collected")     // void: the patient already has the medicine
	ErrInPreparation    = errors.New("prescription is in preparation") // void: the pharmacy has to return it first
	ErrChanged          = errors.New("prescription changed while signing")
	ErrAlreadyVoid      = errors.New("prescription is void")
	ErrVisitClosed      = errors.New("visit is closed")
	ErrVisitNotComplete = errors.New("signed, but the visit was not completed")
	ErrPharmacyNotFound = errors.New("pharmacy not found")
	ErrSigningDown      = errors.New("signing is not available")
	ErrInvalidPin       = errors.New("invalid signing pin")
	ErrPinNotSet        = errors.New("signing pin not set")
)

// SigningLockedError means too many wrong PINs: signing is locked for RetryAfter.
type SigningLockedError struct{ RetryAfter time.Duration }

func (e *SigningLockedError) Error() string { return "signing is locked" }

// ValidationError lists invalid fields (field name -> reason).
type ValidationError struct{ Fields map[string]string }

func (e *ValidationError) Error() string { return "validation failed" }

// SafetyFailedError carries the stop-level issues that blocked a signature.
type SafetyFailedError struct{ Issues []SafetyIssue }

func (e *SafetyFailedError) Error() string { return "safety check failed" }

// Person is a user shown by name.
type Person struct {
	ID       string
	FullName string
}

// PatientRef is the patient shown on a prescription.
type PatientRef struct {
	ID        string
	FullName  string
	MRN       string
	BirthDate string // YYYY-MM-DD
}

// Ingredient is one agent of a compound line. Amount stays a string as the clients type it.
type Ingredient struct {
	AgentCode string `json:"agent_code,omitempty"`
	Name      string `json:"name"`
	Amount    string `json:"amount"`
}

// Compound is a compounded (racikan) line: a form and its ingredients.
type Compound struct {
	Form        string       `json:"form"`
	Ingredients []Ingredient `json:"ingredients"`
}

// Item is one prescription line. Optional text fields are empty when not given; optional numbers are nil.
type Item struct {
	ID            string
	MedicineCode  string
	Name          string
	Strength      string
	Dose          string
	Frequency     string
	DosesPerDay   *int
	Duration      string
	Quantity      string
	QuantityCount *int
	Instructions  string
	Compound      *Compound
	// Controlled is filled only by PatientReader: the medicine is a narcotic or psychotropic (no refill from the app).
	Controlled bool
}

// Destination is where a signed prescription goes.
type Destination struct {
	Kind         string // paper | pharmacy
	PharmacyID   string // pharmacy only
	PharmacyName string // pharmacy only
}

// StatusEvent is one step of the status history.
type StatusEvent struct {
	Status string
	At     time.Time
}

// Prescription is the whole document.
type Prescription struct {
	ID           string
	Number       string // empty for a draft
	Status       string
	Patient      PatientRef
	VisitID      string // empty without a visit
	Doctor       Person
	WeightKg     *float64
	WeightSource string
	Items        []Item
	Destination  *Destination
	CreatedAt    time.Time
	UpdatedAt    time.Time
	SignedAt     *time.Time
	VoidedAt     *time.Time
	VoidReason   string
	History      []StatusEvent

	// The pharmacy hand-off (#24), as the prescriber sees it.
	SentAt          *time.Time
	VerifiedByName  string
	VerifiedAt      *time.Time
	ReadyAt         *time.Time
	ReturnReason    string
	PharmacyNote    string
	CollectedAt     *time.Time
	CollectedByName string
}

// VisibleTo reports whether the doctor or admin with this user id may see the prescription: a draft is private to its
// author, everything else is visible to the facility's readers.
func (p Prescription) VisibleTo(userID string) bool {
	return p.Status != StatusDraft || p.Doctor.ID == userID
}

// Summary is a row of the list ("Recent prescriptions").
type Summary struct {
	ID              string
	Number          string
	Status          string
	PatientID       string
	PatientName     string
	ItemsSummary    string
	SignedAt        *time.Time
	DestinationName string
	CreatedAt       time.Time
}

// DraftInput is the request to create or replace a draft.
type DraftInput struct {
	PatientID    string // create only
	VisitID      string
	WeightKg     *float64
	WeightSource string
	Items        []Item
}

// NewDraft is what the store inserts: the validated draft.
type NewDraft struct {
	PatientID    string
	VisitID      string
	DoctorID     string
	WeightKg     *float64
	WeightSource string
	Items        []Item
	At           time.Time
}

// DraftContent is what the store writes over a draft.
type DraftContent struct {
	VisitID      string
	WeightKg     *float64
	WeightSource string
	Items        []Item
	At           time.Time
}

// SignInput is what the store writes when a draft is signed.
type SignInput struct {
	ActorID     string
	Destination Destination
	Status      string // signed | sent_to_pharmacy
	Safety      []SafetyIssue
	At          time.Time
	// ExpectedUpdatedAt is the updated_at the safety check and the signer saw: a draft edited in between is refused with
	// ErrChanged.
	ExpectedUpdatedAt time.Time
}

// VoidInput is what the store writes when a prescription is voided.
type VoidInput struct {
	ActorID string
	Reason  string
	At      time.Time
}

// Cursor is a keyset position: prescriptions are listed newest first by (CreatedAt, ID).
type Cursor struct {
	At time.Time
	ID string
}

// ListFilter selects prescriptions. Empty fields do not filter. From and To are facility-local days (To inclusive).
type ListFilter struct {
	ViewerID  string // drafts of other doctors are never returned
	DoctorID  string // only this doctor's prescriptions (a doctor lists their own)
	PatientID string
	VisitID   string
	Statuses  []string
	From, To  string
	Limit     int
	Cursor    *Cursor
}

// MedicineRow is one line of a signed prescription, for the current-medicines list.
type MedicineRow struct {
	PrescriptionID string
	SignedAt       time.Time
	SinceDate      string // facility-local day of signing
	Item           Item
}

// Store is the persistence of prescriptions. Every method is scoped to the facility; ErrNotFound for another
// facility's rows.
type Store interface {
	// CreateDraft inserts the draft and its items. ErrNotFound when the patient or visit is not of the facility.
	CreateDraft(ctx context.Context, facilityID string, in NewDraft) (Prescription, error)
	Get(ctx context.Context, facilityID, id string) (Prescription, error)
	// ReplaceDraft replaces visit, weight and items of a draft. ErrSigned when it is no longer a draft.
	ReplaceDraft(ctx context.Context, facilityID, id string, in DraftContent) (Prescription, error)
	// DeleteDraft deletes a draft for good. ErrSigned when it is no longer a draft.
	DeleteDraft(ctx context.Context, facilityID, id string) error
	// Sign moves a draft to its signed status, allocating the number (gapless per facility and year) in the same
	// transaction. ErrSigned when it is no longer a draft, ErrChanged when it was edited since ExpectedUpdatedAt.
	Sign(ctx context.Context, facilityID, id string, in SignInput) (number string, err error)
	// Void marks a signed prescription void. ErrNotSigned (draft), ErrCollected, ErrInPreparation, ErrAlreadyVoid.
	Void(ctx context.Context, facilityID, id string, in VoidInput) error
	// List returns up to Limit+1 rows, newest first (the extra row tells the caller there is a next page).
	List(ctx context.Context, facilityID string, f ListFilter) ([]Summary, error)
	// CurrentMedicines returns the lines of the patient's signed, not void prescriptions signed at or after since,
	// newest prescription first, at most MaxMedicationRows.
	CurrentMedicines(ctx context.Context, facilityID, patientID string, since time.Time) ([]MedicineRow, error)
	// IDsForVisit lists the signed, not void prescriptions of a visit, oldest first.
	IDsForVisit(ctx context.Context, facilityID, visitID string) ([]string, error)
}

// VisitRef is what the module needs to know about a visit (an appointment of the appointments module).
type VisitRef struct {
	ID        string
	PatientID string
	DoctorID  string
	Status    string
}

// Closed reports whether the visit no longer accepts prescriptions: cancelled or a no-show. (A finished visit still
// does: the web completes the visit right after signing, and a doctor may write up afterwards.)
func (v VisitRef) Closed() bool { return v.Status == "cancelled" || v.Status == "no_show" }

// Visits is the consumer-side port to the appointments module (an adapter in cmd/api). ErrNotFound for another facility.
type Visits interface {
	Visit(ctx context.Context, facilityID, id string) (VisitRef, error)
	// Complete finishes the visit as the signing doctor. A visit that is already done is not an error.
	Complete(ctx context.Context, facilityID, doctorID, visitID string) error
}

// PatientProfile is the patient projection the module needs (safety checks read allergies and age from it).
type PatientProfile struct {
	ID        string
	FullName  string
	Sex       string
	BirthDate string // YYYY-MM-DD
	Allergies []string
}

// Patients is the consumer-side port to the patients module. ErrNotFound for another facility.
type Patients interface {
	Profile(ctx context.Context, facilityID, id string) (PatientProfile, error)
}

// Weights is the optional consumer-side port to the records module: the latest measured weight of a patient.
// Without it a prescription without a weight stays without one.
type Weights interface {
	LatestWeightKg(ctx context.Context, facilityID, patientID string) (kg float64, ok bool, err error)
}

// Pharmacy is a destination a prescription can be sent to.
type Pharmacy struct {
	ID   string // the pharmacy facility's id
	Name string
}

// Pharmacies is the optional consumer-side port to the pharmacy directory (#24). Pharmacy returns
// ErrPharmacyNotFound for an id the facility may not send to. Without a port every pharmacy is unknown.
type Pharmacies interface {
	Pharmacy(ctx context.Context, facilityID, pharmacyID string) (Pharmacy, error)
	// Directory is the "Send to" list of the facility: its in-house pharmacy first, then outside pharmacies that opted in.
	Directory(ctx context.Context, facilityID string, q PharmacyQuery) ([]PharmacyListing, error)
}

// Signer is the consumer-side port to the signing PIN and the single-use signing tokens of the auth module (adapter in
// cmd/api). Authorize accepts a token or a PIN of the user; it returns ErrInvalidPin, ErrPinNotSet or
// *SigningLockedError.
type Signer interface {
	Authorize(ctx context.Context, userID, pin, token string) error
}

// SafetyIssue is one finding of the safety check. ItemIndex is the zero based line, -1 for the whole prescription.
type SafetyIssue struct {
	ItemIndex  int    `json:"item_index"`
	Level      string `json:"level"` // stop | warning
	Code       string `json:"code"`
	Message    string `json:"message"`
	ItemID     string `json:"-"`                    // the line's id as the caller sent it (live check)
	Ingredient string `json:"ingredient,omitempty"` // compound ingredient agent code, when the issue is about one
}

// SafetyRequest is what the safety engine of #23 checks.
type SafetyRequest struct {
	FacilityID string
	Patient    PatientProfile
	WeightKg   *float64
	Items      []Item
}

// SafetyResult is the outcome of a safety check: the findings and the names of the checks that ran clean. Drug-drug
// interactions are never checked in the MVP and no result may claim they were.
type SafetyResult struct {
	Issues []SafetyIssue
	Passed []string
}

// SafetyChecker is the port of the safety engine (#23): allergy, age, duplicate therapy, compound dose per kg. The live
// check endpoint and signing call the same function. Stop-level issues block signing. Without a checker nothing is
// checked.
type SafetyChecker interface {
	Check(ctx context.Context, in SafetyRequest) (SafetyResult, error)
}

// Blocking returns the stop-level issues.
func Blocking(issues []SafetyIssue) []SafetyIssue {
	var out []SafetyIssue
	for _, i := range issues {
		if i.Level == LevelStop {
			out = append(out, i)
		}
	}
	return out
}

// PharmacyContact is how a patient reaches the pharmacy of a prescription.
type PharmacyContact struct {
	Name    string
	Address string
	Phone   string
}

// PatientReader reads signed prescriptions for the patient app. It is not facility-role gated: the caller (the
// patientview module) has resolved the account's link to this (facility, patient) pair.
type PatientReader interface {
	// PatientPrescriptions returns the patient's prescriptions that are no draft, newest first, with items (Controlled set).
	PatientPrescriptions(ctx context.Context, facilityID, patientID string, limit int) ([]Prescription, error)
	// PharmacyContact returns name, address and phone of the pharmacy facility; ErrNotFound when unknown.
	PharmacyContact(ctx context.Context, pharmacyFacilityID string) (PharmacyContact, error)
}
