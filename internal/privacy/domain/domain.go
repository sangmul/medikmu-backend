// Package domain holds the privacy module (#29): the patient's view of who accessed their records, and the grants and
// short-lived codes that let a facility other than the treating one open part of a family member's record.
//
// The facility that holds a record always sees its own data (the treatment relationship, an active patient link);
// grants govern other parties.
package domain

import (
	"context"
	"errors"
	"time"
)

// Scopes of a grant or code.
const (
	ScopeKIA     = "kia"
	ScopeRecords = "records"
	ScopeAll     = "all"
)

// Access levels of a grant.
const (
	AccessRead     = "read"
	AccessTreating = "treating" // the treating facility: shown in the list, never changeable
)

// Bases of an access.
const (
	BasisTreatment    = "treatment"
	BasisPatientGrant = "patient_grant"
)

// Code limits.
const (
	CodeTTL        = 10 * time.Minute
	MaxLogLimit    = 100
	DefaultLogSize = 20
)

// Errors. The HTTP layer maps them.
var (
	ErrFamilyMemberNotFound = errors.New("family member not found")
	ErrGrantNotFound        = errors.New("grant not found")
	ErrGrantLocked          = errors.New("grant locked")
	ErrCodeInvalid          = errors.New("code invalid")
	ErrForbidden            = errors.New("forbidden")
	ErrDuplicateCode        = errors.New("duplicate code") // a hash collision; the caller draws a new code
)

// ValidationError lists invalid fields (field name -> reason).
type ValidationError struct{ Fields map[string]string }

func (e *ValidationError) Error() string { return "validation failed" }

// LogEntry is one access to a patient's record, as the patient sees it. Names are joined at read time.
type LogEntry struct {
	ID             string
	FamilyMemberID string
	At             time.Time
	Action         string // view | create | update | export
	Resource       string // record | lab_result | prescription | ...
	ActorName      string
	ActorRole      string
	FacilityName   string
	Basis          string
}

// LogFilter selects a page of the access log. PatientMembers maps each linked patient id to the family member it
// belongs to; MemberIDs are the members asked for (for accesses that name the member, not a patient record).
type LogFilter struct {
	PatientMembers map[string]string
	MemberIDs      []string
	ExcludeActorID string // the patient's own reads are omitted
	From, To       *time.Time
	Limit          int
	Cursor         *LogCursor
}

// LogCursor is a keyset position (newest first).
type LogCursor struct {
	At time.Time
	ID int64
}

// LogPage is a page of the log; Next is nil on the last page.
type LogPage struct {
	Entries []LogEntry
	Next    *LogCursor
}

// Grant lets a facility open part of a family member's record.
type Grant struct {
	ID           string // a uuid, or "treating-<facility id>" for the treating facility
	FacilityID   string
	FacilityName string
	Scope        string
	Access       string
	Allowed      bool
	Locked       bool
	UpdatedAt    time.Time
}

// Redeemed is the result of redeeming a code.
type Redeemed struct {
	GrantID   string
	MemberID  string
	FullName  string
	BirthDate time.Time
	Sex       string
	Scope     string
}

// LinkInfo is an active link of a member as the grant list needs it.
type LinkInfo struct {
	FacilityID   string
	FacilityName string
	LinkedAt     time.Time
}

// Store is the persistence port.
type Store interface {
	// AccessLog returns the audit rows about the patient's records, newest first, limited to the allowlist of actions
	// the patient should see. It reads names at query time.
	AccessLog(ctx context.Context, f LogFilter) (LogPage, error)
	// Grants lists the stored grants of a member.
	Grants(ctx context.Context, memberID string) ([]Grant, error)
	// UpdateGrant sets allowed on a stored grant of a member the user owns (ErrGrantNotFound otherwise).
	UpdateGrant(ctx context.Context, userID, grantID string, allowed bool, now time.Time) (Grant, string, error)
	// HasLinkAt reports whether any member of the user has an active link at the facility.
	HasLinkAt(ctx context.Context, userID, facilityID string) (bool, error)
	// CreateCode stores a code hash for a member and retires the member's older unredeemed codes of the scope.
	CreateCode(ctx context.Context, memberID, userID, scope string, hash []byte, expiresAt, now time.Time) error
	// Redeem consumes a valid code and grants the facility access in one transaction (ErrCodeInvalid otherwise).
	Redeem(ctx context.Context, hash []byte, facilityID, byUserID string, now time.Time) (Redeemed, error)
	// Allowed reports whether the facility may open the scope of the member: the treating facility always, any other
	// only through an allowed grant of that scope (or all).
	Allowed(ctx context.Context, facilityID, memberID, scope string, now time.Time) (bool, error)
}

// Members is the access rule and the member's links (the links module).
type Members interface {
	// Owns returns nil when the user owns the member, ErrFamilyMemberNotFound otherwise.
	Owns(ctx context.Context, userID, memberID string) error
	// PatientIDs returns the member's actively linked patient ids.
	PatientIDs(ctx context.Context, userID, memberID string) ([]string, error)
	// Links returns the member's active links with the facility names.
	Links(ctx context.Context, userID, memberID string) ([]LinkInfo, error)
	// MemberIDsOf lists every family member the user owns.
	MemberIDsOf(ctx context.Context, userID string) ([]string, error)
}
