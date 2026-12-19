package domain

import (
	"context"
	"errors"
	"strings"
	"time"
)

// Referral errors.
var (
	ErrReferralNotFound   = errors.New("referral not found")
	ErrReferralOpen       = errors.New("referral open")
	ErrChecksNotConfirmed = errors.New("checks not confirmed")
)

// Referral directions and statuses.
const (
	RefOut = "out"
	RefIn  = "in"

	RefLetterSent       = "letter_sent"
	RefHospitalAccepted = "accepted_by_hospital"
	RefAmbulance        = "ambulance_on_the_way"
	RefArrived          = "arrived"
	RefCancelled        = "cancelled"
	RefWaiting          = "waiting_for_you"
	RefAccepted         = "accepted"
	RefDeclined         = "declined"
)

// Letter is the clinical content of an outgoing referral.
type Letter struct {
	Diagnosis, Done, Medicines, Allergy string
	SignedBy                            string
}

// Ambulance is the vehicle of an outgoing referral.
type Ambulance struct{ Driver, Plate, Crew string }

// RefChecks are the confirmations before an incoming referral is accepted.
type RefChecks struct{ Bed, Doctor bool }

// HospitalSummary is the receiving hospital's summary.
type HospitalSummary struct {
	Text string
	Read bool
}

// Referral is an outgoing or incoming referral.
type Referral struct {
	ID, Direction, AdmissionID string
	PatientName, Age, Sex      string
	Reason                     string
	Urgent                     bool
	Facility                   string
	Status                     string
	CreatedAt                  time.Time
	Events                     []Event
	Letter                     *Letter
	Ambulance                  *Ambulance
	AcceptedBy                 string
	Checks                     *RefChecks
	DeclinedReason             string
	Summary                    *HospitalSummary
	AdmissionCreatedID         string
	Bed                        string // bed of the stay an accepted referral created
}

// Open reports whether the referral still waits for something.
func (r Referral) Open() bool {
	switch r.Status {
	case RefLetterSent, RefHospitalAccepted, RefAmbulance, RefWaiting:
		return true
	}
	return false
}

// NewReferral is a referral to insert.
type NewReferral struct {
	Direction, AdmissionID, PatientName, Age, Sex, Reason, Facility string
	Urgent                                                          bool
	Letter                                                          *Letter
	CreatedBy                                                       string
	Now                                                             time.Time
}

// ReferralFilter selects referrals.
type ReferralFilter struct {
	Direction, Status, AdmissionID string
	OpenOnly                       bool
	Limit                          int
	Cursor                         string
}

// ArrivedResult is the outcome of a patient arriving at the receiving hospital.
type ArrivedResult struct {
	Referral  Referral
	Admission *Admission
}

// LeaveNoteFor is the discharge note of a referred patient.
func LeaveNoteFor(facility, reason string) string {
	return strings.TrimSpace("Referred to " + facility + ". " + reason)
}

// ReferralStore persists referrals. Every method filters by facility.
type ReferralStore interface {
	CreateReferral(ctx context.Context, facilityID string, n NewReferral) (Referral, error)
	Referral(ctx context.Context, facilityID, id string) (Referral, error)
	ListReferrals(ctx context.Context, facilityID string, f ReferralFilter) ([]Referral, string, error)
	HospitalAccepts(ctx context.Context, facilityID, id, acceptedBy string, now time.Time) (Referral, error)
	Dispatch(ctx context.Context, facilityID, id string, a Ambulance, now time.Time) (Referral, error)
	ReferralArrived(ctx context.Context, facilityID, id, byName string, now time.Time) (ArrivedResult, error)
	AddReferralSummary(ctx context.Context, facilityID, id, text string, now time.Time) (Referral, error)
	ReadReferralSummary(ctx context.Context, facilityID, id string) (Referral, error)
	CancelReferral(ctx context.Context, facilityID, id string, now time.Time) (Referral, error)
	SetReferralChecks(ctx context.Context, facilityID, id string, c RefChecks) (Referral, error)
	AcceptReferral(ctx context.Context, facilityID, id string, r AdmitRecord) (Referral, Admission, error)
	DeclineReferral(ctx context.Context, facilityID, id, reason string, now time.Time) (Referral, error)
}
