// Package domain holds the compliance module's types, rules and ports. No HTTP or SQL here.
package domain

import (
	"context"
	"errors"
	"math"
	"time"
)

// ExpiringDays is how many days before its end a permit or paper counts as expiring.
const ExpiringDays = 60

// MaxYearsAhead is how far in the future an end date may lie.
const MaxYearsAhead = 15

// Errors.
var (
	ErrForbidden     = errors.New("forbidden")
	ErrNotApplicable = errors.New("compliance does not apply to this facility kind")
	ErrUnknownKind   = errors.New("unknown document kind")
	ErrUserNotFound  = errors.New("user is not a member of this facility")
)

// ValidationError lists invalid fields (field name -> reason).
type ValidationError struct{ Fields map[string]string }

func (e *ValidationError) Error() string { return "validation failed" }

// Profile is what the standards check needs from the manager. Dates are YYYY-MM-DD, "" for none.
type Profile struct {
	Dental, Inpatient, Delivery, Lab, Hours24, OnDutyDoctor bool
	Beds, Nutritionists, LabTechs, Midwives                 int
	Surgery                                                 string // none | minor | major
	OpsLead                                                 string
	WasteMOUUntil, PermitDate                               string
	Confirmed                                               map[string]bool
}

// DefaultProfile is what a clinic that never saved gets.
func DefaultProfile() Profile { return Profile{Surgery: "none", Confirmed: map[string]bool{}} }

// Document kinds.
const (
	KindSOP           = "sop"
	KindEnvironment   = "environment"
	KindAppointment   = "appointment"
	KindPuskesmas     = "puskesmas"
	KindAccreditation = "accreditation"
)

// DocKind describes one paper the clinic keeps.
type DocKind struct {
	Kind   string
	Label  string
	HasEnd bool
}

// DocKinds lists the papers in display order.
var DocKinds = []DocKind{
	{KindSOP, "Internal rules (SOP)", false},
	{KindEnvironment, "Environmental document (UKL-UPL / SPPL)", false},
	{KindAppointment, "Appointment letter of the operational lead", false},
	{KindPuskesmas, "Coordination with the Puskesmas", true},
	{KindAccreditation, "Accreditation certificate", true},
}

// KindByName finds a kind.
func KindByName(name string) (DocKind, bool) {
	for _, k := range DocKinds {
		if k.Kind == name {
			return k, true
		}
	}
	return DocKind{}, false
}

// Doc is a stored paper.
type Doc struct {
	Kind, Reference, Date, Until, Note, FileID string
}

// States of a paper or permit.
const (
	StateNone     = "none"
	StateValid    = "valid"
	StateExpiring = "expiring"
	StateExpired  = "expired"
	StateNoEnd    = "no_end"
	StateNoDate   = "no_date"
	StateMissing  = "missing"
)

// DaysLeft is the number of whole days from today to the end day (0 on the end day, negative after it).
func DaysLeft(today time.Time, end string, zone *time.Location) (int, bool) {
	e, err := time.ParseInLocation("2006-01-02", end, zone)
	if err != nil {
		return 0, false
	}
	t := time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, zone)
	return int(math.Round(e.Sub(t).Hours() / 24)), true
}

// EndState classifies an end date: expired once the end day has passed, expiring within ExpiringDays (the end day included).
func EndState(days int) string {
	switch {
	case days < 0:
		return StateExpired
	case days <= ExpiringDays:
		return StateExpiring
	default:
		return StateValid
	}
}

// Permit kinds.
const (
	PermitSTR  = "str"
	PermitSIP  = "sip"
	PermitSTRA = "stra"
	PermitSIPA = "sipa"
)

// PermitKindsFor lists the permits a role must hold; nil when the role needs none.
func PermitKindsFor(role string) []string {
	switch role {
	case "doctor", "nurse":
		return []string{PermitSTR, PermitSIP}
	case "pharmacist":
		return []string{PermitSTRA, PermitSIPA}
	}
	return nil
}

// Permit is one registration of a person: a number and an end date ("" for none).
type Permit struct{ Number, End string }

// Person is a team member with the permits of their role.
type Person struct {
	UserID, Name, Role string
	Permits            map[string]Permit
}

// Member is a facility member as the team port reports it.
type Member struct{ UserID, FullName, Role string }

// Ports.

// Store persists the profile and the papers.
type Store interface {
	Profile(ctx context.Context, facilityID string) (Profile, bool, error)
	SaveProfile(ctx context.Context, facilityID, userID string, p Profile) error
	Docs(ctx context.Context, facilityID string) ([]Doc, error)
	SaveDoc(ctx context.Context, facilityID, userID string, d Doc) error
	DeleteDoc(ctx context.Context, facilityID, kind string) error
}

// Facilities tells what kind of facility a caller works in.
type Facilities interface {
	Kind(ctx context.Context, facilityID string) (string, error)
}

// Team lists a facility's members (trusted in-process call, no authorization of its own).
type Team interface {
	Members(ctx context.Context, facilityID string) ([]Member, error)
}

// Credentials reads and writes the practitioner credentials, the single store of STR/SIP/STRA/SIPA.
type Credentials interface {
	// Permits returns the stored permits of the users (a user without a record is absent from the map).
	Permits(ctx context.Context, userIDs []string) (map[string]map[string]Permit, error)
	// SetPermits replaces the given kinds of a user's permits; a changed number clears the licence verification.
	SetPermits(ctx context.Context, userID string, permits map[string]Permit) error
}

// Files checks and claims an uploaded permit document.
type Files interface {
	AttachToFacility(ctx context.Context, ownerUserID, facilityID, purpose string, fileIDs []string) error
}

// Incidents counts the open work of the incident register and the waste log (the quality module), for the summary.
type Incidents interface {
	OpenIncidents(ctx context.Context, facilityID string) (open, overdue int, err error)
	OverdueWaste(ctx context.Context, facilityID string) (int, error)
}
