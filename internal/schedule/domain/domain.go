// Package domain holds the schedule module's types, errors and ports: a doctor's weekly working hours and leave
// (time off) in a facility. Bookable slots are computed from them by the pure slots package. No HTTP or SQL here.
package domain

import (
	"context"
	"errors"
	"time"

	"github.com/sangmul/medikmu-backend/internal/schedule/slots"
)

// Roles are the strings carried in the access token. Kept local so this module does not import auth.
const (
	roleAdmin  = "admin"
	roleDoctor = "doctor"
	roleNurse  = "nurse"
	roleStaff  = "staff"
)

// CanRead reports whether a facility role may view hours, leave, availability and slots.
func CanRead(role string) bool {
	switch role {
	case roleAdmin, roleDoctor, roleNurse, roleStaff:
		return true
	}
	return false
}

// CanEdit reports whether the caller may change the schedule of target: an admin, or the doctor themself.
func CanEdit(role, callerID, targetID string) bool {
	return role == roleAdmin || (role == roleDoctor && callerID == targetID)
}

// Leave types.
const (
	LeaveAnnual   = "annual"
	LeaveSick     = "sick"
	LeaveTraining = "training"
	LeaveOther    = "other"
)

// ValidLeaveType reports whether t is a known leave type.
func ValidLeaveType(t string) bool {
	switch t {
	case LeaveAnnual, LeaveSick, LeaveTraining, LeaveOther:
		return true
	}
	return false
}

// Limits.
const (
	MaxLeaveDays        = 366
	MaxAvailabilityDays = 62
	MaxNoteRunes        = 500
	MaxRoomRunes        = 100
	MaxHourRows         = 56 // 7 days x 8 ranges
	MinVisitMinutes     = 5
	MaxVisitMinutes     = 240
)

// Leave is a time-off period of one doctor; both dates are inclusive civil dates (YYYY-MM-DD).
type Leave struct {
	ID         string
	FacilityID string
	DoctorID   string
	From       string
	To         string
	Type       string
	Note       string
	CreatedBy  string
	CreatedAt  time.Time
}

// Doctor is what the schedule needs to know about a doctor member of a facility.
type Doctor struct {
	UserID      string
	Timezone    string // IANA name of the facility
	SlotMinutes int    // profile visit length
	Bookable    bool
}

// Visit is a booked appointment of the doctor, supplied by the appointments module (#13).
type Visit struct {
	ID          string
	StartsAt    time.Time
	Minutes     int
	PatientName string
	Reason      string
	Status      string
}

// Appointments is the optional consumer-side port to the appointments module. It is implemented by the adapter in
// cmd/api/scheduling.go; a service built without a source (tests) treats nobody as having any visits.
type Appointments interface {
	// Busy returns the intervals within [from, to) occupied by non-cancelled, non-open appointments of the doctor.
	Busy(ctx context.Context, facilityID, doctorID string, from, to time.Time) ([]slots.Interval, error)
	// Booked returns the booked (not yet completed or cancelled) visits of the doctor starting within [from, to).
	Booked(ctx context.Context, facilityID, doctorID string, from, to time.Time) ([]Visit, error)
}

// Sentinel errors.
var (
	ErrNotFound  = errors.New("not found")
	ErrForbidden = errors.New("forbidden")
)

// ValidationError lists invalid fields (field name -> reason).
type ValidationError struct{ Fields map[string]string }

func (e *ValidationError) Error() string { return "validation failed" }

// LeaveOverlapError is returned when a new leave overlaps an existing one of the same doctor.
type LeaveOverlapError struct{ From, To string }

func (e *LeaveOverlapError) Error() string { return "leave overlaps an existing leave" }

// Store is the persistence port. Every method is scoped to a facility: a user or leave of another facility is
// indistinguishable from a missing one (ErrNotFound).
type Store interface {
	// Doctor returns the doctor member (role doctor) of the facility with the facility time zone and profile defaults.
	Doctor(ctx context.Context, facilityID, userID string) (Doctor, error)
	// Hours returns the weekly ranges ordered by weekday, start.
	Hours(ctx context.Context, facilityID, userID string) ([]slots.HourRange, error)
	// ReplaceHours replaces the whole week atomically.
	ReplaceHours(ctx context.Context, facilityID, userID string, hours []slots.HourRange) error
	// ListLeaves returns leaves with To >= from and From <= to (empty bound = unbounded), ordered by From.
	ListLeaves(ctx context.Context, facilityID, userID, from, to string) ([]Leave, error)
	// CreateLeave inserts the leave, or returns *LeaveOverlapError when it overlaps an existing one.
	CreateLeave(ctx context.Context, l Leave) (Leave, error)
	GetLeave(ctx context.Context, facilityID, id string) (Leave, error)
	DeleteLeave(ctx context.Context, facilityID, id string) error
}
