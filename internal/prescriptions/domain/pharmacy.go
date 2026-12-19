package domain

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// The pharmacy hand-off (#24). A prescription sent to a pharmacy is the one thing in the system that is visible across
// facilities, deliberately narrow: the pharmacy reads only what it needs to dispense (PharmacyRx), selected by the
// pharmacy's own facility id and never through the prescriber's filters.

// Pharmacy facility roles (the strings carried in the access token).
const (
	rolePharmacist = "pharmacist"
	roleStaff      = "staff"
)

// CanListPharmacies reports whether a role may read the "Send to" directory: the prescribers and their admin.
func CanListPharmacies(role string) bool { return role == roleDoctor || role == roleAdmin }

// CanReadPharmacy reports whether a role of the pharmacy facility may read its queue.
func CanReadPharmacy(role string) bool {
	return role == rolePharmacist || role == roleAdmin || role == roleStaff
}

// CanActPharmacy reports whether a role may verify, return, mark ready and hand over: pharmacists, and admin and staff
// only while the facility does not require a pharmacist.
func CanActPharmacy(role string, pharmacistRequired bool) bool {
	return role == rolePharmacist || (!pharmacistRequired && (role == roleAdmin || role == roleStaff))
}

// Collected by.
const (
	CollectedByPatient = "patient_or_guardian"
	CollectedByOther   = "other"
)

// CollectedByKinds are the accepted values of collected_by.
var CollectedByKinds = []string{CollectedByPatient, CollectedByOther}

// Limits of the pharmacy endpoints.
const (
	MinReturnReasonRunes = 5
	MaxReturnReasonRunes = 300
	MaxPharmacyNoteRunes = 500
	MinCollectorRunes    = 3
	MaxCollectorRunes    = 120
	DefaultPharmacyLimit = 50
	MaxPharmacyLimit     = 100
)

// PharmacyStatuses are the statuses a pharmacy may see and filter by. DefaultQueue is what the queue shows by default.
var (
	PharmacyStatuses = []string{StatusSentToPharmacy, StatusPreparing, StatusReadyForPickup, StatusReturnedToDoctor, StatusCollected, StatusVoid}
	DefaultQueue     = []string{StatusSentToPharmacy, StatusPreparing, StatusReadyForPickup}
)

// transitions is the state machine of a prescription: from -> allowed next statuses. collected and void are terminal.
var transitions = map[string][]string{
	StatusDraft:            {StatusSigned, StatusSentToPharmacy},
	StatusSigned:           {StatusVoid},
	StatusSentToPharmacy:   {StatusPreparing, StatusReturnedToDoctor, StatusVoid},
	StatusPreparing:        {StatusReadyForPickup, StatusReturnedToDoctor},
	StatusReadyForPickup:   {StatusCollected},
	StatusReturnedToDoctor: {StatusSentToPharmacy, StatusVoid},
}

// CanTransition reports whether a prescription may move from one status to another.
func CanTransition(from, to string) bool {
	for _, s := range transitions[from] {
		if s == to {
			return true
		}
	}
	return false
}

// Errors of the hand-off.
var (
	ErrPharmacistRequired = errors.New("a pharmacist is required")
	ErrIDNotChecked       = errors.New("the collector's id was not checked")
)

// InvalidTransitionError means the prescription is not in a status the action starts from.
type InvalidTransitionError struct{ From, To string }

func (e *InvalidTransitionError) Error() string {
	return fmt.Sprintf("invalid transition from %s to %s", e.From, e.To)
}

// PharmacyListing is a destination of the "Send to" list. Kind is in_house for a pharmacy of the clinic's own owner.
type PharmacyListing struct {
	ID        string
	Name      string
	Kind      string // in_house | external
	Address   string
	Phone     string
	IsDefault bool
}

// Pharmacy kinds.
const (
	PharmacyInHouse  = "in_house"
	PharmacyExternal = "external"
)

// PharmacyQuery filters the directory.
type PharmacyQuery struct {
	Q     string
	Limit int
}

// PharmacyPatient is the identity a pharmacy sees: enough to hand the medicine over, no MRN, phone, address or NIK.
type PharmacyPatient struct {
	FullName    string
	BirthDate   string
	Sex         string
	Allergies   []string
	PaymentType string
}

// PharmacyRx is a prescription as the pharmacy sees it. It never carries diagnoses, notes, the prescriber's patient id
// or record number; PatientID and PrescriberFacilityID are for the audit rows only and never leave the service.
type PharmacyRx struct {
	ID                 string
	Number             string
	Status             string
	Patient            PharmacyPatient
	WeightKg           *float64
	PrescriberName     string
	PrescriberFacility string
	Items              []Item
	SentAt             time.Time
	VerifiedByName     string
	VerifiedAt         *time.Time
	ReadyAt            *time.Time

	// The detail view only.
	PharmacyNote    string
	ReturnReason    string
	CollectedAt     *time.Time
	CollectedByName string
	History         []StatusEvent

	PatientID            string
	PrescriberFacilityID string
	PrescriberID         string
	VisitID              string // the visit it was written at, when it has one
}

// PharmacyCounts are the queue tallies.
type PharmacyCounts struct {
	SentToPharmacy int
	Preparing      int
	ReadyForPickup int
	CollectedToday int
}

// PharmacyFilter selects the pharmacy's queue. From and To are days of the pharmacy's timezone (To inclusive).
type PharmacyFilter struct {
	PharmacyID string
	Statuses   []string
	Q          string
	From, To   string
	Limit      int
	Cursor     *Cursor
	Now        time.Time
}

// Collection is who took the medicine.
type Collection struct {
	Kind          string // patient_or_guardian | other
	CollectorName string // other only
}

// TransitionInput is one pharmacy action. Dispense, when set, runs while the prescription row is locked and the status
// is still the old one; an error aborts the action and nothing changes.
type TransitionInput struct {
	To         string
	ActorID    string
	Note       string
	Reason     string
	At         time.Time
	Collection *Collection
	Dispense   func(ctx context.Context, p PharmacyRx) error
	// Guard runs first, under the same lock: an error aborts the action (verify and ready use it for the pharmacist's checks).
	Guard func(ctx context.Context, p PharmacyRx) error
}

// ResendInput is what the store writes when a returned prescription goes to a pharmacy again.
type ResendInput struct {
	ActorID           string
	Destination       Destination
	Safety            []SafetyIssue
	At                time.Time
	ExpectedUpdatedAt time.Time
}

// PharmacyStore is the cross-facility persistence of the hand-off. Every method selects with the pharmacy's own facility
// id (pharmacy_facility_id = pharmacyID), never with the prescriber's; ErrNotFound for a prescription addressed to
// another pharmacy.
type PharmacyStore interface {
	// PharmacyList returns up to Limit+1 rows (newest sent first) and the queue counts.
	PharmacyList(ctx context.Context, f PharmacyFilter) ([]PharmacyRx, PharmacyCounts, error)
	PharmacyGet(ctx context.Context, pharmacyID, id string) (PharmacyRx, error)
	// PharmacyTransition applies a status change under a row lock. *InvalidTransitionError when the state machine
	// does not allow it (a concurrent action that won the race gives this too).
	PharmacyTransition(ctx context.Context, pharmacyID, id string, in TransitionInput) (PharmacyRx, error)
	// Resend sends a returned prescription of the facility to a pharmacy again. *InvalidTransitionError when it is not
	// returned, ErrChanged when it was edited since ExpectedUpdatedAt.
	Resend(ctx context.Context, facilityID, id string, in ResendInput) error
}

// Settings is the consumer-side port to the facility settings (facilities module): whether a pharmacist is required.
type Settings interface {
	PharmacistRequired(ctx context.Context, facilityID string) (bool, error)
}

// Notice says what happened to a prescription, for the notifications module. It holds ids and the number only.
type Notice struct {
	PharmacyFacilityID   string
	PrescriberFacilityID string
	PrescriberID         string
	PatientID            string
	PrescriptionID       string
	Number               string
}

// Notifier is the optional port to the notifications module. Delivery is best effort: errors are logged, never returned
// to the pharmacy.
type Notifier interface {
	// Returned tells the prescriber a pharmacy sent the prescription back.
	Returned(ctx context.Context, n Notice) error
	// Ready tells the patient the medicine can be picked up.
	Ready(ctx context.Context, n Notice) error
}

// Dispenser is the hook to the pharmacy agent (stock deduction, sale, optional bill line). Dispense must be idempotent
// per prescription id: it may run again for one prescription when the status change that follows it fails to commit.
type Dispenser interface {
	Dispense(ctx context.Context, p PharmacyRx) error
}
