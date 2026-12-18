// Package domain holds the appointments module's types, errors and ports: the calendar of visits of a facility,
// booked by staff (this module's HTTP API) or by patients (the patient app, which calls the same service). No HTTP
// or SQL here.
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

// CanUse reports whether a facility role may use the staff calendar at all.
func CanUse(role string) bool {
	switch role {
	case roleAdmin, roleDoctor, roleNurse, roleStaff:
		return true
	}
	return false
}

// OwnVisitsOnly reports whether the role only sees and changes visits of their own (a doctor).
func OwnVisitsOnly(role string) bool { return role == roleDoctor }

// Kinds of appointment.
const (
	KindInPerson = "inperson" // follow-up or regular visit
	KindNew      = "new"      // new patient
	KindOpen     = "open"     // an open walk-in block: not a visit, never blocks booking
)

// ValidKind reports whether k is a known kind.
func ValidKind(k string) bool { return k == KindInPerson || k == KindNew || k == KindOpen }

// Visit types. Video is only stored: there is no video provider yet.
const (
	VisitInPerson = "inperson"
	VisitVideo    = "video"
)

// ValidVisitType reports whether t is a known visit type.
func ValidVisitType(t string) bool { return t == VisitInPerson || t == VisitVideo }

// Statuses. The wire values are snake_case (docs/api-conventions.md).
const (
	StatusBooked      = "booked"
	StatusWaiting     = "waiting"
	StatusInRoom      = "in_room"
	StatusAtLab       = "at_lab"
	StatusBackFromLab = "back_from_lab"
	StatusDone        = "done"
	StatusCancelled   = "cancelled"
	StatusNoShow      = "no_show"
)

// Statuses lists every valid status.
var Statuses = []string{StatusBooked, StatusWaiting, StatusInRoom, StatusAtLab, StatusBackFromLab, StatusDone, StatusCancelled, StatusNoShow}

// ValidStatus reports whether s is a known status.
func ValidStatus(s string) bool {
	for _, v := range Statuses {
		if v == s {
			return true
		}
	}
	return false
}

// Occupies reports whether an appointment in this status and kind takes up the doctor's time (and so takes part in
// the overlap rule and in slot computation).
func Occupies(status, kind string) bool {
	return kind != KindOpen && status != StatusCancelled && status != StatusNoShow
}

// Cancellable reports whether a visit in this status can still be cancelled: before it is in the room.
func Cancellable(status string) bool { return status == StatusBooked || status == StatusWaiting }

// Sources of an appointment.
const (
	SourceStaff   = "staff"   // booked by clinic staff in the web app
	SourceBooking = "booking" // instant booking by a patient on a listed slot
	SourceRequest = "request" // a patient's request outside working hours or as a new patient, awaiting approval
)

// Warnings returned with a successful booking or move.
const WarningOutsideHours = "outside_working_hours"

// Limits.
const (
	MinMinutes        = 10
	MaxMinutes        = 240
	MaxReasonRunes    = 200
	MaxNoteRunes      = 500
	MaxRangeDays      = 42 // list
	MaxCountRangeDays = 93 // counts
	DefaultListLimit  = 200
	MaxListLimit      = 500
)

// Person is a user shown by name (a doctor, the actor of an event).
type Person struct {
	ID       string
	FullName string
}

// PatientRef is the registered patient of an appointment, as shown on the calendar.
type PatientRef struct {
	ID        string
	FullName  string
	MRN       string
	BirthDate time.Time // calendar date
	Sex       string
	Allergies []string // shown on the queue for safety; filled by the store
}

// RequestedPatient is the snapshot a patient app copies at booking time; the patients row is created at check-in.
type RequestedPatient struct {
	FullName       string `json:"full_name"`
	BirthDate      string `json:"birth_date"` // YYYY-MM-DD
	Sex            string `json:"sex"`
	Phone          string `json:"phone,omitempty"`
	FamilyMemberID string `json:"family_member_id,omitempty"`
}

// Appointment is one calendar entry.
type Appointment struct {
	ID         string
	FacilityID string
	Doctor     Person
	// Patient is set for a registered patient; RequestedPatient for a not yet checked-in patient-app booking.
	Patient          *PatientRef
	RequestedPatient *RequestedPatient
	FamilyMemberID   string
	BookedByUserID   string

	StartsAt time.Time
	EndsAt   time.Time
	Minutes  int
	// Date and Time are the local day and "HH:MM" in the facility time zone; filled by the service, not stored.
	Date string
	Time string

	Kind              string
	VisitType         string
	Status            string
	Reason            string
	Note              string
	Room              string
	BookingCode       string
	Source            string
	ReminderRequested bool
	// The patient app's booking fields (#27).
	ReasonCode   string // a code of the doctor's reasons, or other; empty for a staff booking
	ReasonNote   string
	FeeAmount    *int64 // the doctor's fee at booking, rupiah
	CancelReason string
	CheckedInAt  *time.Time
	CalledAt     *time.Time
	CallCount    int
	CallSeq      int64 // facility-wide sequence number of the latest call, 0 if never called
	InRoomAt     *time.Time
	CompletedAt  *time.Time
	CreatedBy    string
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// Event is one status the appointment entered.
type Event struct {
	Status string
	At     time.Time
	Actor  *Person
}

// Leave is the part of a doctor's leave the appointments module needs.
type Leave struct {
	Until string // last day, YYYY-MM-DD
	Type  string
}

// Schedule is the consumer-side port to the schedule module (implemented in cmd/api/main.go). It is optional: without
// it there is no leave and every time is within working hours.
type Schedule interface {
	// LeaveOn returns the leave of the doctor covering the civil date, or nil.
	LeaveOn(ctx context.Context, facilityID, doctorID, date string) (*Leave, error)
	// HoursAt reports whether [start, start+minutes) lies inside one working range of the doctor, and that range's room.
	HoursAt(ctx context.Context, facilityID, doctorID string, start time.Time, minutes int) (within bool, room string, err error)
}

// Interval is a half-open instant range during which a doctor is busy.
type Interval struct{ Start, End time.Time }

// BookedVisit is a visit that someone must move if the doctor's hours or availability change.
type BookedVisit struct {
	ID          string
	StartsAt    time.Time
	Minutes     int
	PatientName string
	Reason      string
	Status      string
}

// PatientVisits summarises a patient's visits for the patient list.
type PatientVisits struct {
	NextAppointmentAt *time.Time // earliest upcoming appointment: in the future, not cancelled, no-show or done
	LastVisitDate     string     // local date of the last done visit, "" if none
}

// Sentinel errors.
var (
	ErrNotFound        = errors.New("not found")
	ErrForbidden       = errors.New("forbidden")
	ErrNotMovable      = errors.New("appointment is not booked")
	ErrNotCancellable  = errors.New("appointment can no longer be cancelled")
	ErrPatientNotFound = errors.New("patient not found")
	ErrDoctorNotFound  = errors.New("doctor not found")
	ErrCodeTaken       = errors.New("booking code already used") // store: retry with another code
	ErrPatientRequired = errors.New("patient required")          // check-in of a booking without a linked patient
)

// InvalidTransitionError is returned when the status change is not allowed from the visit's current status.
type InvalidTransitionError struct{ From, To string }

func (e *InvalidTransitionError) Error() string {
	return "invalid transition " + e.From + " to " + e.To
}

// ValidationError lists invalid fields (field name -> reason).
type ValidationError struct{ Fields map[string]string }

func (e *ValidationError) Error() string { return "validation failed" }

// SlotTakenError is returned when the doctor already has a non-cancelled visit overlapping the requested time.
// It carries no patient data: only the id and local start time of the other visit.
type SlotTakenError struct {
	ConflictID   string
	ConflictTime string // local "HH:MM"
}

func (e *SlotTakenError) Error() string { return "slot is taken" }

// DoctorOnLeaveError is returned when the doctor is on leave on the requested day.
type DoctorOnLeaveError struct{ Until, Type string }

func (e *DoctorOnLeaveError) Error() string { return "doctor is on leave" }

// ListFilter selects appointments of one facility within [From, To).
type ListFilter struct {
	From, To  time.Time
	DoctorID  string
	PatientID string
	Statuses  []string
	Kinds     []string
	Cursor    *Cursor
	Limit     int
}

// Cursor is a keyset position ordered by (starts_at, id).
type Cursor struct {
	StartsAt time.Time
	ID       string
}

// DayCount is the number of appointments on one local day.
type DayCount struct {
	Date  string
	Count int
}

// Change is a partial update. A nil field is left alone.
type Change struct {
	DoctorID *string
	StartsAt *time.Time
	Minutes  *int
	Reason   *string
	Note     *string
	Room     *string
	// RequireBooked makes the update fail with ErrNotMovable unless the status is still booked (checked atomically
	// with the update, so a concurrent check-in cannot be overwritten).
	RequireBooked bool
}

// Store is the persistence port. Every method is scoped to a facility: a row of another facility is
// indistinguishable from a missing one (ErrNotFound).
type Store interface {
	RequestStore
	BookingStore

	// Timezone returns the IANA time zone of the facility.
	Timezone(ctx context.Context, facilityID string) (string, error)
	// Doctor returns the doctor member (role doctor) of the facility, or ErrDoctorNotFound.
	Doctor(ctx context.Context, facilityID, doctorID string) (Person, error)

	// Create inserts the appointment (status booked) and its first event. a.Patient.ID names the registered patient.
	// Errors: ErrPatientNotFound, ErrDoctorNotFound, *SlotTakenError, ErrCodeTaken.
	Create(ctx context.Context, a Appointment, actorID string) (Appointment, error)
	Get(ctx context.Context, facilityID, id string) (Appointment, error)
	Events(ctx context.Context, facilityID, id string) ([]Event, error)
	// Update applies the change. Errors: ErrNotFound, ErrNotMovable, ErrDoctorNotFound, *SlotTakenError.
	Update(ctx context.Context, facilityID, id string, ch Change) (Appointment, error)
	// Cancel sets status cancelled while the status is booked or waiting and records the event. A cancelled
	// appointment is returned unchanged (idempotent). Errors: ErrNotFound, ErrNotCancellable.
	Cancel(ctx context.Context, facilityID, id, actorID, reason string, at time.Time) (Appointment, error)
	// List returns up to f.Limit+1 rows ordered by (starts_at, id).
	List(ctx context.Context, facilityID string, f ListFilter) ([]Appointment, error)
	// Counts returns the number of occupying, non-open appointments per local day (days without any are absent).
	Counts(ctx context.Context, facilityID, tz string, from, to time.Time, doctorID string) ([]DayCount, error)
	// Busy returns the intervals of occupying appointments of the doctor overlapping [from, to).
	Busy(ctx context.Context, facilityID, doctorID string, from, to time.Time) ([]Interval, error)
	// Booked returns visits with status booked (not open blocks) of the doctor starting within [from, to).
	Booked(ctx context.Context, facilityID, doctorID string, from, to time.Time) ([]BookedVisit, error)
	// Transition changes the status atomically (UPDATE ... WHERE status = ANY(t.From)), links a patient when t.PatientID
	// is set, writes the status event and, for a call, assigns the next facility call_seq, all in one transaction.
	// Errors: ErrNotFound, *InvalidTransitionError (details name the current status), ErrPatientNotFound.
	Transition(ctx context.Context, facilityID, id string, t Transition) (Appointment, error)
	// CallSettings returns the facility's call settings, or the defaults if none were saved.
	CallSettings(ctx context.Context, facilityID string) (CallSettings, error)
	// SaveCallSettings upserts the call settings (call_seq is untouched).
	SaveCallSettings(ctx context.Context, facilityID, actorID string, c CallSettings) error
	// PatientVisits answers for many patients at once (no N+1). Patients without data are absent from the map.
	PatientVisits(ctx context.Context, facilityID, tz string, patientIDs []string, now time.Time) (map[string]PatientVisits, error)
}
