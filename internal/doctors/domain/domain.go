// Package domain holds the doctors module's types, errors and storage port: the doctor directory of a facility
// and each doctor's profile (specialty, licences, visit length, fees, booking flags). No HTTP or SQL here.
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

// CanRead reports whether a facility role may view the directory and profiles.
func CanRead(role string) bool {
	switch role {
	case roleAdmin, roleDoctor, roleNurse, roleStaff:
		return true
	}
	return false
}

// CanEdit reports whether the caller may edit the profile of target: an admin, or the doctor themself.
func CanEdit(role, callerID, targetID string) bool {
	return role == roleAdmin || (role == roleDoctor && callerID == targetID)
}

// Specialty values (snake_case of the web's specialty list). The specialty also drives the chart layout.
const (
	SpecPediatrics      = "pediatrics"
	SpecGeneralPractice = "general_practice"
	SpecInternalMed     = "internal_medicine"
	SpecCardiology      = "cardiology"
	SpecObgyn           = "obgyn"
	SpecDentistry       = "dentistry"
	SpecDermatology     = "dermatology"
	SpecOphthalmology   = "ophthalmology"
	SpecPsychiatry      = "psychiatry"
	SpecENT             = "ent"
	SpecNeurology       = "neurology"
	SpecOrthopedics     = "orthopedics"
)

// ValidSpecialty reports whether s is a known specialty.
func ValidSpecialty(s string) bool {
	switch s {
	case SpecPediatrics, SpecGeneralPractice, SpecInternalMed, SpecCardiology, SpecObgyn, SpecDentistry,
		SpecDermatology, SpecOphthalmology, SpecPsychiatry, SpecENT, SpecNeurology, SpecOrthopedics:
		return true
	}
	return false
}

// Profile defaults, used for a doctor member who has not saved a profile yet.
const (
	DefaultSpecialty   = SpecGeneralPractice
	DefaultSlotMinutes = 30
)

// ValidSlotMinutes are the allowed visit lengths.
var ValidSlotMinutes = []int{10, 15, 20, 30, 45, 60}

// MaxFeeIDR caps a consultation fee (integer rupiah) as a sanity bound.
const MaxFeeIDR int64 = 100_000_000

// Profile is the editable part of a doctor's profile.
type Profile struct {
	Phone          string
	Specialty      string
	Title          string
	Bio            string
	STRNumber      string
	STRExpiry      string // YYYY-MM-DD or empty
	SIPNumber      string
	SIPExpiry      string // YYYY-MM-DD or empty
	SlotMinutes    int
	FeeInPersonIDR int64
	FeeVideoIDR    int64
	Bookable       bool
	ListedPublicly bool
}

// DefaultProfile is what a doctor without a saved profile looks like.
func DefaultProfile() Profile {
	return Profile{Specialty: DefaultSpecialty, SlotMinutes: DefaultSlotMinutes}
}

// Doctor is a member with role doctor of one facility plus their profile there.
type Doctor struct {
	UserID   string
	FullName string
	Email    string
	JoinedAt time.Time
	Profile
	UpdatedAt time.Time // zero until a profile is first saved
}

// Cursor is a keyset pagination position (name, then id).
type Cursor struct {
	Name string // lower-cased full name
	ID   string
}

// ListFilter selects a page of doctors.
type ListFilter struct {
	Query     string
	Specialty string
	Bookable  *bool
	Cursor    *Cursor
	Limit     int
}

// Page is one page of results.
type Page struct {
	Doctors []Doctor
	Next    *Cursor // nil when there are no more
}

// Sentinel errors.
var (
	ErrNotFound  = errors.New("doctor not found")
	ErrForbidden = errors.New("forbidden")
)

// ValidationError lists invalid fields (field name -> reason).
type ValidationError struct{ Fields map[string]string }

func (e *ValidationError) Error() string { return "validation failed" }

// Store is the persistence port. Every method is scoped to a facility: a user of another facility, or a member
// who is not a doctor here, is indistinguishable from a missing one (ErrNotFound).
type Store interface {
	// List returns up to f.Limit+1 doctor members ordered by name, with profile defaults where no row exists.
	List(ctx context.Context, facilityID string, f ListFilter) ([]Doctor, error)
	Get(ctx context.Context, facilityID, userID string) (Doctor, error)
	// Save replaces the profile of a doctor member (upsert). ErrNotFound when userID is not a doctor of the facility.
	Save(ctx context.Context, facilityID, userID string, p Profile, at time.Time) (Doctor, error)
}
