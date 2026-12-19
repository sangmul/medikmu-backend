// Package domain holds the duty roster types (#69): shifts, swaps and the rules that need no database.
package domain

import (
	"context"
	"errors"
	"time"
)

// Roles carried in the access token.
const (
	RoleAdmin  = "admin"
	RoleDoctor = "doctor"
	RoleNurse  = "nurse"
	RoleStaff  = "staff"
)

// Shifts.
const (
	Morning   = "morning"   // 07:00-13:59
	Afternoon = "afternoon" // 14:00-20:59
	Night     = "night"     // 21:00-06:59, after midnight it belongs to the previous day's night
)

// Shifts in day order.
var Shifts = []string{Morning, Afternoon, Night}

// Shift roles.
const (
	DoctorOnDuty       = "doctor_on_duty"
	SurgeonOnCall      = "surgeon_on_call"
	AnaesthetistOnCall = "anaesthetist_on_call"
	ClinicDoctor       = "clinic_doctor"
)

// ValidShift reports whether s is a shift.
func ValidShift(s string) bool { return s == Morning || s == Afternoon || s == Night }

// ValidRole reports whether s is a shift role.
func ValidRole(s string) bool {
	switch s {
	case DoctorOnDuty, SurgeonOnCall, AnaesthetistOnCall, ClinicDoctor:
		return true
	}
	return false
}

// Swap kinds and statuses.
const (
	KindSwap = "swap"
	KindOff  = "off"

	WaitingColleague = "waiting_colleague"
	Waiting          = "waiting"
	Approved         = "approved"
	Declined         = "declined"
)

// Errors.
var (
	ErrForbidden           = errors.New("forbidden")
	ErrShiftNotFound       = errors.New("shift not found")
	ErrSwapNotFound        = errors.New("swap not found")
	ErrAlreadyOnShift      = errors.New("already on shift")
	ErrRestRule            = errors.New("rest rule violation")
	ErrNotOnThatShift      = errors.New("not on that shift")
	ErrCoverRequired       = errors.New("cover required")
	ErrBadTransition       = errors.New("invalid status transition")
	ErrRequestClosed       = errors.New("request closed")
	ErrWaitingForColleague = errors.New("waiting for colleague")
	ErrRequesterNotOnShift = errors.New("requester not on shift")
	ErrCoverAlreadyOnShift = errors.New("cover already on shift")
)

// ValidationError lists the fields that failed.
type ValidationError struct{ Fields map[string]string }

func (e *ValidationError) Error() string { return "validation failed" }

// ShiftAt returns the roster date (YYYY-MM-DD) and shift that a moment belongs to. Hours 00:00-06:59 are the previous day's night.
func ShiftAt(t time.Time, loc *time.Location) (date, shift string) {
	l := t.In(loc)
	switch h := l.Hour(); {
	case h < 7:
		return l.AddDate(0, 0, -1).Format("2006-01-02"), Night
	case h < 14:
		return l.Format("2006-01-02"), Morning
	case h < 21:
		return l.Format("2006-01-02"), Afternoon
	}
	return l.Format("2006-01-02"), Night
}

// Shift is a doctor on a shift.
type Shift struct {
	ID, Date, Shift string
	DoctorID        string
	Doctor          string
	Specialty       string
	Role            string
	Phone           string
}

// Swap is a swap or day-off request.
type Swap struct {
	ID, Kind  string
	Requester string
	RequestID string // requester user id
	CoverID   string
	Cover     string
	Date      string
	Shift     string
	Reason    string
	Status    string
	Note      string
}

// Open is a shift in range without a doctor on duty.
type Open struct{ Date, Shift string }

// RestConflict reports whether adding a doctor_on_duty shift (date, shift) breaks the rest rule given the doctor's other doctor_on_duty
// shifts (as "date|shift" keys): not the morning after a night, and not a night before a morning.
func RestConflict(date, shift string, dutyKeys map[string]bool, loc *time.Location) bool {
	d, err := time.ParseInLocation("2006-01-02", date, loc)
	if err != nil {
		return false
	}
	prev := d.AddDate(0, 0, -1).Format("2006-01-02")
	next := d.AddDate(0, 0, 1).Format("2006-01-02")
	switch shift {
	case Morning:
		return dutyKeys[prev+"|"+Night]
	case Night:
		return dutyKeys[next+"|"+Morning]
	}
	return false
}

// NewShift is a shift to add.
type NewShift struct {
	Date, Shift, DoctorID, Doctor, Specialty, Role, Phone, CreatedBy string
}

// NewSwap is a request to add.
type NewSwap struct {
	Kind, RequesterID, Requester, CoverID, Cover, Date, Shift, Reason, Status string
}

// Store persists the roster. Every method filters by facility.
type Store interface {
	AddShift(ctx context.Context, facilityID string, n NewShift) (Shift, error)
	DeleteShift(ctx context.Context, facilityID, id string) error
	Range(ctx context.Context, facilityID, from, to string) ([]Shift, []Swap, error)
	DoctorsOn(ctx context.Context, facilityID, date, shift string) ([]string, error)
	CreateSwap(ctx context.Context, facilityID string, n NewSwap) (Swap, error)
	Swap(ctx context.Context, facilityID, id string) (Swap, error)
	Agree(ctx context.Context, facilityID, id, coverID string) (Swap, error)
	Decide(ctx context.Context, facilityID, id string, approve bool, note, by string) (Swap, error)
	OnShift(ctx context.Context, facilityID, userID, date, shift string) (bool, error)
}

// Staff looks up facility members.
type Staff interface {
	Member(ctx context.Context, facilityID, userID string) (Member, bool, error)
}

// Member is a facility member.
type Member struct{ ID, Name, Role string }
