// Package domain holds the inpatient capacity types (Phase 5 #64): settings, wards, beds and the stay-day rules of a Klinik Utama.
// No HTTP or SQL here.
package domain

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Errors. Handlers map them to HTTP statuses.
var (
	ErrForbidden      = errors.New("forbidden")
	ErrNotAvailable   = errors.New("inpatient not available")
	ErrBedNotFound    = errors.New("bed not found")
	ErrBedNotCleaning = errors.New("bed not cleaning")
	ErrBedOccupied    = errors.New("bed occupied")
	ErrBedNotOutOfSvc = errors.New("bed not out of service")
)

// BedsInUseError is returned when lowering the bed count would remove a bed that is not available. Min is the lowest count allowed.
type BedsInUseError struct{ Min int }

func (e *BedsInUseError) Error() string { return fmt.Sprintf("beds in use: minimum %d", e.Min) }

// ValidationError lists invalid fields.
type ValidationError struct{ Fields map[string]string }

func (e *ValidationError) Error() string { return "validation failed" }

// Roles carried in the access token.
const (
	RoleAdmin  = "admin"
	RoleDoctor = "doctor"
	RoleNurse  = "nurse"
	RoleStaff  = "staff"
)

// Klinik Utama rules (Permenkes 11/2025 as the web client has them).
const (
	MaxBeds     = 30
	MaxStayDays = 7
	BedsPerWard = 10
)

// Bed statuses.
const (
	StatusAvailable    = "available"
	StatusOccupied     = "occupied"
	StatusCleaning     = "cleaning"
	StatusOutOfService = "out_of_service"
)

// ValidStatus reports whether s is a bed status.
func ValidStatus(s string) bool {
	switch s {
	case StatusAvailable, StatusOccupied, StatusCleaning, StatusOutOfService:
		return true
	}
	return false
}

// Wards are fixed A, B and C.
var Wards = []string{"A", "B", "C"}

// BedName is the name of the bed at ordinal i (0 is A-01, 10 is B-01, 29 is C-10).
func BedName(i int) string { return fmt.Sprintf("%s-%02d", Wards[i/BedsPerWard], i%BedsPerWard+1) }

// BedWard is the ward of the bed at ordinal i.
func BedWard(i int) string { return Wards[i/BedsPerWard] }

// Settings is a facility's inpatient configuration.
type Settings struct {
	FacilityID      string
	Enabled         bool
	OnDutyConfirmed bool
	BedCount        int
	MajorSurgery    bool
	UpdatedAt       *time.Time
}

// SettingsInput is the editable part of Settings.
type SettingsInput struct {
	Enabled         bool
	OnDutyConfirmed bool
	BedCount        int
}

// Stay is the active admission that occupies a bed.
type Stay struct {
	ID          string
	Number      string
	PatientName string
	Age         string
	Sex         string
	Diagnosis   string
	DoctorName  string
	AdmittedAt  time.Time
}

// Bed is one bed with its occupant (nil unless occupied).
type Bed struct {
	ID          string
	Name        string
	Ward        string
	Ordinal     int
	Status      string
	Reason      string
	StatusSince time.Time
	Stay        *Stay
}

// BedFilter narrows a bed list.
type BedFilter struct{ Ward, Status string }

// StayDay is the day of the stay: the admission day is day 1, counted in local calendar days.
func StayDay(admittedAt, now time.Time, loc *time.Location) int {
	a := admittedAt.In(loc)
	n := now.In(loc)
	ad := time.Date(a.Year(), a.Month(), a.Day(), 0, 0, 0, 0, time.UTC)
	nd := time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, time.UTC)
	d := int(nd.Sub(ad).Hours()/24) + 1
	if d < 1 {
		d = 1
	}
	return d
}

// OverStay is a stay past the limit; NearLimit is the limit day itself.
func OverStay(day int) bool  { return day > MaxStayDays }
func NearLimit(day int) bool { return day == MaxStayDays }

// Plan is what a bed-count change does to the beds.
type Plan struct {
	Add    []int // ordinals to create
	Remove []int // ordinals to delete
}

// PlanResize returns the beds to add or remove to reach count, given the current beds. Lowering removes the highest ordinals and
// only when each is available; otherwise it returns a BedsInUseError whose Min is the lowest count that keeps every busy bed.
func PlanResize(current []Bed, count int) (Plan, error) {
	have := map[int]Bed{}
	top := 0
	minKeep := 0
	for _, b := range current {
		have[b.Ordinal] = b
		if b.Ordinal+1 > top {
			top = b.Ordinal + 1
		}
		if b.Status != StatusAvailable && b.Ordinal+1 > minKeep {
			minKeep = b.Ordinal + 1
		}
	}
	var p Plan
	if count >= top {
		for i := top; i < count; i++ {
			p.Add = append(p.Add, i)
		}
		return p, nil
	}
	if count < minKeep {
		return Plan{}, &BedsInUseError{Min: minKeep}
	}
	for i := count; i < top; i++ {
		if _, ok := have[i]; ok {
			p.Remove = append(p.Remove, i)
		}
	}
	return p, nil
}

// Counts are the bed board counters.
type Counts struct {
	Total, Occupied, Free, Cleaning, OutOfService, OverStay, DueToday, AdmittedToday int
}

// Occupants supplies the active admissions (implemented with admissions, #65). A nil Occupants means no stays.
type Occupants interface {
	// Stays returns the active stays of the facility keyed by bed id.
	Stays(ctx context.Context, facilityID string) (map[string]Stay, error)
	// AdmittedSince counts admissions of the facility at or after t.
	AdmittedSince(ctx context.Context, facilityID string, t time.Time) (int, error)
}

// Facilities tells what kind a facility is.
type Facilities interface {
	Kind(ctx context.Context, facilityID string) (string, error)
	// Profile is the letterhead for printed letters.
	Profile(ctx context.Context, facilityID string) (Profile, error)
}

// Store persists settings and beds. Every method filters by facility.
type Store interface {
	// Settings returns the saved settings, or the defaults for a facility that has none.
	Settings(ctx context.Context, facilityID string) (Settings, error)
	// Save writes the settings and resizes the beds in one transaction; err is a *BedsInUseError when beds are busy.
	Save(ctx context.Context, facilityID, userID string, in SettingsInput) (Settings, error)
	Beds(ctx context.Context, facilityID string, f BedFilter) ([]Bed, error)
	// MarkCleaned moves a cleaning bed to available (ErrBedNotCleaning otherwise).
	MarkCleaned(ctx context.Context, facilityID, bedID string) (Bed, error)
	// SetOutOfService takes a free bed out of service (reason required) or brings it back.
	SetOutOfService(ctx context.Context, facilityID, bedID string, out bool, reason string) (Bed, error)
}
