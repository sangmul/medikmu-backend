package domain

import (
	"context"
	"regexp"
	"strings"
	"time"
)

// Diagnosis kinds and statuses.
const (
	KindPrimary   = "primary"
	KindSecondary = "secondary"

	StatusActive   = "active"
	StatusWorkup   = "workup"
	StatusResolved = "resolved"
)

// ValidKind reports whether k is a diagnosis kind.
func ValidKind(k string) bool { return k == KindPrimary || k == KindSecondary }

// ValidStatus reports whether s is a diagnosis status.
func ValidStatus(s string) bool { return s == StatusActive || s == StatusWorkup || s == StatusResolved }

var codeRe = regexp.MustCompile(`^[A-Z][0-9]{2}(\.[0-9A-Z]{1,4})?$`)

// NormalizeCode upper-cases and trims a typed code and inserts the dot of a four character code typed without it
// ("j069" becomes "J06.9"). It does not check the format: see ValidCode.
func NormalizeCode(s string) string {
	c := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(s), " ", ""))
	if len(c) > 3 && !strings.Contains(c, ".") {
		c = c[:3] + "." + c[3:]
	}
	return c
}

// ValidCode reports whether a normalized code has the ICD-10 shape (letter, two digits, optional dot and suffix).
func ValidCode(c string) bool { return codeRe.MatchString(c) }

// Diagnosis is one entry on a patient's chart.
type Diagnosis struct {
	ID        string
	PatientID string
	VisitID   string // empty when not tied to a visit
	Code      string // empty for a working diagnosis without ICD-10
	Title     string
	Kind      string
	Status    string
	Note      string
	Since     string // YYYY-MM-DD
	// ResolvedOn is set only while Status is resolved.
	ResolvedOn    string
	AddedBy       Person
	CreatedAt     time.Time
	RemovedAt     *time.Time
	RemovedReason string
}

// HasCode reports whether the diagnosis carries an ICD-10 code.
func (d Diagnosis) HasCode() bool { return d.Code != "" }

// DiagnosisFilter selects a patient's diagnoses.
type DiagnosisFilter struct {
	Statuses       []string
	VisitID        string
	IncludeRemoved bool
	Cursor         *Cursor
	Limit          int
}

// DiagnosisStore is the persistence port for diagnoses. Every method is scoped to a facility.
type DiagnosisStore interface {
	// CreateDiagnosis inserts d (ID, CreatedAt and AddedBy name are assigned). Errors: ErrPrimaryExists.
	CreateDiagnosis(ctx context.Context, facilityID string, d Diagnosis) (Diagnosis, error)
	// GetDiagnosis returns a diagnosis that is not removed, or ErrNotFound.
	GetDiagnosis(ctx context.Context, facilityID, id string) (Diagnosis, error)
	// SaveDiagnosis writes the editable fields of a diagnosis that is not removed. Errors: ErrNotFound, ErrPrimaryExists.
	SaveDiagnosis(ctx context.Context, facilityID string, d Diagnosis) (Diagnosis, error)
	// RemoveDiagnosis soft-removes a diagnosis that is not removed and returns it. Errors: ErrNotFound.
	RemoveDiagnosis(ctx context.Context, facilityID, id, actorID, reason string, at time.Time) (Diagnosis, error)
	// ListDiagnoses returns up to f.Limit+1 entries newest first (by created_at, id).
	ListDiagnoses(ctx context.Context, facilityID, patientID string, f DiagnosisFilter) ([]Diagnosis, error)
}
