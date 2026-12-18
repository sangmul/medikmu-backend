// Package domain holds the growth module (#32): measurements of children and the WHO z-scores worked out from them on
// read. One backend serves the web Growth tab and the patient app's Buku KIA growth screen.
package domain

import (
	"context"
	"errors"
	"time"
)

// Roles.
const (
	roleAdmin  = "admin"
	roleDoctor = "doctor"
	roleNurse  = "nurse"
)

// CanRead reports whether a staff role may record and read measurements.
func CanRead(role string) bool { return role == roleAdmin || role == roleDoctor || role == roleNurse }

// CanVoid reports whether a staff role may void a measurement.
func CanVoid(role string) bool { return role == roleAdmin || role == roleDoctor }

// Errors. Handlers map them to HTTP statuses.
var (
	ErrForbidden            = errors.New("forbidden")
	ErrPatientNotFound      = errors.New("patient not found")
	ErrMeasurementNotFound  = errors.New("measurement not found")
	ErrMeasurementExists    = errors.New("measurement exists")
	ErrAlreadyVoided        = errors.New("already voided")
	ErrBirthDateMissing     = errors.New("birth date missing")
	ErrFamilyMemberNotFound = errors.New("family member not found")
)

// ValidationError lists invalid fields (field name -> reason).
type ValidationError struct{ Fields map[string]string }

func (e *ValidationError) Error() string { return "validation failed" }

// UnlikelyError means a value is beyond the WHO limits and was not confirmed.
type UnlikelyError struct{ Results []Result }

func (e *UnlikelyError) Error() string { return "measurement unlikely" }

// Limits of a measurement.
const (
	MinWeightKg, MaxWeightKg = 0.5, 30.0
	MinLengthCm, MaxLengthCm = 35.0, 130.0
	MinHeadCm, MaxHeadCm     = 25.0, 60.0
	MinVoidReasonRunes       = 3
	MaxVoidReasonRunes       = 200
	MaxNoteRunes             = 200
	MaxRows                  = 300
)

// Measurement is one day's weighing and measuring of a child.
type Measurement struct {
	ID         string
	FacilityID string
	PatientID  string
	Date       string // YYYY-MM-DD
	AgeDays    int
	WeightKg   *float64
	LengthCm   *float64
	HeadCm     *float64
	Lying      bool
	Note       string
	RecordedBy string // user id
	By         string // display name
	RecordedAt time.Time
	Void       *Void
}

// Void records why a measurement no longer counts. The row is kept.
type Void struct {
	At     time.Time
	By     string
	Reason string
}

// Subject is the child a measurement belongs to.
type Subject struct {
	ID        string
	BirthDate string // YYYY-MM-DD, empty when unknown
	Sex       string // M | F
}

// Patients is the consumer-side port to the patients module (an adapter in cmd/api): the child of this facility.
type Patients interface {
	Subject(ctx context.Context, facilityID, patientID string) (Subject, error)
}

// Store persists measurements. Every method is scoped to a facility.
type Store interface {
	// Create inserts the measurement. ErrMeasurementExists when the child has a non-voided one that day.
	Create(ctx context.Context, m Measurement) (Measurement, error)
	// List returns the patient's measurements ascending by date; voided ones only when includeVoided. From and To are dates ("" = open).
	List(ctx context.Context, facilityID, patientID, from, to string, includeVoided bool) ([]Measurement, error)
	Get(ctx context.Context, facilityID, id string) (Measurement, error)
	// Void marks it voided. ErrAlreadyVoided, ErrMeasurementNotFound.
	Void(ctx context.Context, facilityID, id, userID, reason string, at time.Time) (Measurement, error)
}

// Link is one facility record of a family member.
type Link struct {
	PatientID    string
	FacilityID   string
	FacilityName string
}

// Member is a family member of the caller with the records they are linked to.
type Member struct {
	ID        string
	Sex       string // M | F
	BirthDate string // YYYY-MM-DD, empty when unknown
	Links     []Link
}

// Members is the access rule for the patient app: ErrFamilyMemberNotFound for a member the user does not own.
type Members interface {
	Member(ctx context.Context, userID, memberID string) (Member, error)
}
