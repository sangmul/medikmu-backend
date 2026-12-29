package domain

import (
	"context"
	"errors"
	"time"
)

// Request statuses.
const (
	RequestPending  = "pending"
	RequestApproved = "approved"
	RequestDeclined = "declined"
	RequestExpired  = "expired"
)

// Why a booking became a request instead of an instant appointment.
const (
	WhyOutsideHours = "outside_working_hours"
	WhyNewPatient   = "new_patient"
	WhyNoSlotChosen = "no_slot_chosen"
)

// ValidWhy reports whether w is a known reason for a request.
func ValidWhy(w string) bool {
	return w == WhyOutsideHours || w == WhyNewPatient || w == WhyNoSlotChosen
}

// ValidRequestStatus reports whether s is a stored request status.
func ValidRequestStatus(s string) bool {
	switch s {
	case RequestPending, RequestApproved, RequestDeclined, RequestExpired:
		return true
	}
	return false
}

// Request limits.
const (
	MaxDeclineRunes      = 300
	MaxPhoneRunes        = 30
	DefaultApproveMinute = 30
	DefaultRequestLimit  = 50
	MaxRequestLimit      = 200
	// RequestMaxAge is how long a request may stay pending; it also expires once its preferred time has passed.
	RequestMaxAge = 7 * 24 * time.Hour
)

// Request is a patient's booking request awaiting approval by the clinic.
type Request struct {
	ID                string
	FacilityID        string
	RequestedByUserID string
	FamilyMemberID    string
	// Patient is the snapshot copied at request time (full name, birth date, sex, family member id).
	Patient RequestedPatient
	// Doctor is nil when the patient chose no doctor.
	Doctor            *Person
	PreferredStartsAt time.Time
	// Date and Time are the local day and "HH:MM" in the facility time zone; filled by the service, not stored.
	Date, Time    string
	VisitType     string
	Reason        string
	WhyRequest    string
	ContactPhone  string // PII: returned to staff only, never logged
	Status        string
	DeclineReason string
	ResolvedBy    string
	ResolvedAt    *time.Time
	AppointmentID string
	CreatedAt     time.Time
}

// RequestCursor is a keyset position ordered by (created_at, id).
type RequestCursor struct {
	CreatedAt time.Time
	ID        string
}

// RequestFilter selects requests of one facility. Status "" means every status.
type RequestFilter struct {
	Status string
	// DoctorID, when set, keeps requests addressed to that doctor or to nobody (a doctor's view).
	DoctorID string
	Cursor   *RequestCursor
	Limit    int
}

// Approval is what the store writes when a request is approved: the appointment to insert (status booked) and who
// resolved it.
type Approval struct {
	Appointment Appointment
	ActorID     string
	At          time.Time
}

// RequestNotifier is the optional consumer-side port that tells the parent a request was resolved (push through the
// notifications module). Implementations must not block the request and must never log the decline reason.
type RequestNotifier interface {
	RequestResolved(ctx context.Context, r Request)
}

// Errors of the request flow.
var (
	// ErrRequestResolved: the request is no longer pending (approved, declined or expired).
	ErrRequestResolved = errors.New("request already resolved")
	// ErrDoctorRequired: approving a request that names no doctor without giving one.
	ErrDoctorRequired = errors.New("doctor required")
)

// RequestStore is the persistence port of appointment requests; the appointments Store embeds it. Every method but
// ExpireRequests is scoped to a facility.
type RequestStore interface {
	// CreateRequest inserts a pending request. Errors: ErrDoctorNotFound (named doctor is not a doctor of the facility).
	CreateRequest(ctx context.Context, r Request) (Request, error)
	// GetRequest returns the request or ErrNotFound.
	GetRequest(ctx context.Context, facilityID, id string) (Request, error)
	// ListRequests returns up to f.Limit+1 requests ordered by (created_at, id).
	ListRequests(ctx context.Context, facilityID string, f RequestFilter) ([]Request, error)
	// PendingRequestTotal counts the pending requests of the facility in one query.
	PendingRequestTotal(ctx context.Context, facilityID string) (int, error)
	// ApproveRequest marks the request approved and inserts the appointment (with its first event) in ONE transaction:
	// any failure leaves the request pending. Of two concurrent calls exactly one wins; the other gets
	// ErrRequestResolved. Errors: ErrNotFound, ErrRequestResolved, ErrDoctorNotFound, ErrPatientNotFound,
	// *SlotTakenError, ErrCodeTaken (retry with another booking code).
	ApproveRequest(ctx context.Context, facilityID, id string, ap Approval) (Request, Appointment, error)
	// DeclineRequest marks a pending request declined. Errors: ErrNotFound, ErrRequestResolved.
	DeclineRequest(ctx context.Context, facilityID, id, actorID, reason string, at time.Time) (Request, error)
	// ExpireRequests marks every pending request of every facility whose preferred time is before now or that was
	// created before cutoff as expired and returns them. This is the one deliberately cross-facility query (a job).
	ExpireRequests(ctx context.Context, now, cutoff time.Time) ([]Request, error)
}
