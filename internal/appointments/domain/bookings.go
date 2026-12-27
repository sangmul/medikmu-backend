package domain

import (
	"context"
	"errors"
	"time"
)

// Patient bookings (Phase 2 #27): the patient app's view of an appointment. On the server a booking is an appointments row
// with source "booking"; these types are the patient-facing projection and the ports to the modules that know the doctor
// directory and the family.

// Patient-facing statuses. check_in_open is not stored: it is confirmed with check_in.available.
const (
	BookingConfirmed  = "confirmed"
	BookingCheckedIn  = "checked_in"
	BookingInProgress = "in_progress"
	BookingCompleted  = "completed"
	BookingCancelled  = "cancelled"
	BookingNoShow     = "no_show"
)

// BookingStatus maps the staff flow to the patient enum.
func BookingStatus(staff string) string {
	switch staff {
	case StatusBooked:
		return BookingConfirmed
	case StatusWaiting:
		return BookingCheckedIn
	case StatusInRoom, StatusAtLab, StatusBackFromLab:
		return BookingInProgress
	case StatusDone:
		return BookingCompleted
	case StatusCancelled:
		return BookingCancelled
	case StatusNoShow:
		return BookingNoShow
	}
	return staff
}

// Booking rules.
const (
	MaxBookingDaysAhead      = 60
	MaxBookingsPerDay        = 30
	MaxReasonNoteRunes       = 300
	MaxCancelReasonRunes     = 200
	DuplicateWindow          = 2 * time.Hour
	DefaultBookingLimit      = 20
	MaxBookingLimit          = 50
	ReasonOther              = "other"
	CheckInMethodApp         = "app"
	CheckInMethodQR          = "qr"
	QueueNotCheckedIn        = "not_checked_in"
	QueueWaiting             = "waiting"
	QueueCalled              = "called"
	QueueInRoom              = "in_room"
	QueueDone                = "done"
	EstimatedMinutesPerVisit = 10
)

// Booking errors. Handlers map them to the patient API codes.
var (
	ErrPatientConflict      = errors.New("appointment has another patient")
	ErrBookingNotFound      = errors.New("booking not found")
	ErrFamilyMemberNotFound = errors.New("family member not found")
	ErrSlotUnavailable      = errors.New("slot unavailable")
	ErrBookingInPast        = errors.New("booking in the past")
	ErrBookingTooFar        = errors.New("booking too far ahead")
	ErrVisitTypeUnsupported = errors.New("visit type unsupported")
	ErrDuplicateBooking     = errors.New("duplicate booking")
	ErrRateLimited          = errors.New("too many bookings today")
	ErrNotCheckedIn         = errors.New("booking not checked in")
	ErrCheckInNotOpen       = errors.New("check-in not open")
	ErrAlreadyCheckedIn     = errors.New("already checked in")
	ErrBookingNotActive     = errors.New("booking not active")
)

// BookerFilter selects a patient's own bookings.
type BookerFilter struct {
	Scope          string // upcoming | past | all
	FamilyMemberID string
	Now            time.Time
	Limit          int
	Offset         int
}

// BookingStore is the patient-facing part of the store. Every method is scoped to the booking account.
type BookingStore interface {
	// DoneVisits lists the completed visits of a patient of the facility, newest first (the patient app's history). From and
	// To are instants (To exclusive); either may be zero.
	DoneVisits(ctx context.Context, facilityID, patientID string, from, to time.Time, limit, offset int) ([]Appointment, error)
	// LinkPatient sets the patient of an appointment of the facility that has none (idempotent for the same patient).
	// ErrNotFound, ErrPatientNotFound (not a patient of the facility), ErrPatientConflict (another patient is set).
	LinkPatient(ctx context.Context, facilityID, id, patientID string) error
	// BookerGet returns an appointment booked by the user, or ErrNotFound for any other.
	BookerGet(ctx context.Context, userID, id string) (Appointment, error)
	// BookerList returns up to f.Limit+1 bookings: upcoming first (soonest first), then past (latest first).
	BookerList(ctx context.Context, userID string, f BookerFilter) ([]Appointment, error)
	// CountBookedSince counts the appointments the user created at or after since (cancelled ones included).
	CountBookedSince(ctx context.Context, userID string, since time.Time) (int, error)
	// HasBookingWith tells whether the account booked the family member with that doctor and the booking is not cancelled (chat's rule).
	HasBookingWith(ctx context.Context, userID, familyMemberID, facilityID, doctorUserID string) (bool, error)
	// HasVisitSince tells whether the facility has a not cancelled booking or visit of the patient (by record, or by family member
	// for a booking from the app not yet checked in) starting at or after since (staff-initiated chat's rule).
	HasVisitSince(ctx context.Context, facilityID, patientID, familyMemberID string, since time.Time) (bool, error)
	// DuplicateBooking reports whether the family member already has an active booking with the doctor starting in [from, to).
	DuplicateBooking(ctx context.Context, userID, familyMemberID, facilityID, doctorID string, from, to time.Time) (bool, error)
	// QueueAhead counts the doctor's appointments of the same local day that start before `before`, were checked in and
	// are not done (waiting, in room, at the lab).
	QueueAhead(ctx context.Context, facilityID, doctorID string, dayStart, dayEnd, before time.Time) (int, error)
}

// BookableDoctor is a listed, bookable doctor as the booking flow needs it. It comes from the public directory.
type BookableDoctor struct {
	ProfileID      string // the public doctor id
	UserID         string
	FacilityID     string
	Name           string
	Specialty      string // code
	SpecialtyLabel string
	SlotMinutes    int
	FeeInPerson    int64
	FeeVideo       int64 // 0: no video visits
	Facility       FacilityInfo
	Reasons        []Reason
}

// FacilityInfo is the facility of a doctor as the patient sees it.
type FacilityInfo struct{ ID, Name, Address, Phone, Timezone string }

// Reason is a reason for a visit a patient can pick.
type Reason struct{ Code, Label string }

// OpenSlot is one candidate start time of the doctor's grid.
type OpenSlot struct {
	StartsAt  time.Time
	Available bool
}

// Directory is the consumer-side port to the doctor directory (adapter in cmd/api). Methods answer ErrDoctorNotFound for a
// doctor who is not listed and bookable.
type Directory interface {
	// ByProfile resolves the public doctor id.
	ByProfile(ctx context.Context, profileID string) (BookableDoctor, error)
	// ByUser resolves a doctor of a facility, for rendering a booking made earlier. A doctor who is no longer listed still
	// resolves (the booking must stay readable); only name, specialty and facility are meaningful then.
	ByUser(ctx context.Context, facilityID, userID string) (BookableDoctor, error)
	// Slots returns the doctor's slot grid over the civil dates [from, to] in the facility time zone.
	Slots(ctx context.Context, facilityID, userID, from, to string) ([]OpenSlot, error)
}

// FamilyMember is the part of a family member a booking snapshots.
type FamilyMember struct {
	ID, FullName, BirthDate, Sex string
}

// Family is the consumer-side port to the family module: Member answers ErrFamilyMemberNotFound for a member that does
// not exist or belongs to someone else.
type Family interface {
	Member(ctx context.Context, userID, memberID string) (FamilyMember, error)
}

// BookingEvents tells the patient app (over the realtime gateway) that a booking changed. Ids and the patient status enum only.
type BookingEvents interface {
	BookingUpdated(userID, bookingID, status string)
}
