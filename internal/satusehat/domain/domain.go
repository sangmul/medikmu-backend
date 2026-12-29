// Package domain holds the SATUSEHAT connector's types and ports: a per-facility connection, the outbox of finished visits to send
// and the gateway to the national platform. Nothing here knows HTTP or SQL.
package domain

import (
	"context"
	"errors"
	"time"
)

// Errors.
var (
	ErrForbidden       = errors.New("forbidden")
	ErrNotConnected    = errors.New("not connected")
	ErrNoEncryptionKey = errors.New("encryption key not configured")
	ErrNotFound        = errors.New("not found")
	ErrPatientNoNIK    = errors.New("patient has no NIK")
	ErrOperatorNoNIK   = errors.New("operator has no NIK saved")
)

// ValidationError lists invalid fields (field name -> reason).
type ValidationError struct{ Fields map[string]string }

func (e *ValidationError) Error() string { return "validation failed" }

// Outbox statuses.
const (
	StatusPending = "pending"
	StatusSent    = "sent"
	StatusFailed  = "failed"
)

// Error codes kept on an outbox row. They are the only thing stored about a failure: the remote message can echo patient data.
const (
	CodeAuthFailed      = "auth_failed"
	CodePatientNotFound = "patient_not_found"
	CodeRejected        = "rejected"
	// CodePractitionerMissing: the visit's doctor has no NIK saved, so SATUSEHAT cannot be told who saw the patient.
	CodePractitionerMissing  = "practitioner_missing"
	CodePractitionerNotFound = "practitioner_not_found"
	CodeUnavailable          = "unavailable"
)

// MaxAttempts is how many times a visit is tried before it is marked failed (unavailable errors only; others fail at once).
const MaxAttempts = 6

// Connection is a facility's SATUSEHAT account. The secret is never part of it.
type Connection struct {
	FacilityID, OrganizationID, ClientID string
	Enabled                              bool
	EnabledSince, LastCheckAt            *time.Time
	LastCheckOK                          *bool
	UpdatedAt                            time.Time
}

// Credentials are what the gateway needs to act for a facility.
type Credentials struct{ OrganizationID, ClientID, ClientSecret string }

// Queue counts the outbox of a facility.
type Queue struct{ Pending, Sent, Failed int }

// Failure is a visit that could not be sent: ids and a code only.
type Failure struct {
	ID, AppointmentID, Code string
	Attempts                int
	At                      time.Time
}

// Sent is a visit the platform accepted: the id it gave the Encounter and when.
type Sent struct {
	AppointmentID, EncounterID string
	At                         time.Time
}

// Job is one visit to send.
type Job struct {
	ID, FacilityID, AppointmentID string
	Attempts                      int
}

// Visit is what a job is built from.
type Visit struct {
	AppointmentID, PatientID, DoctorID, NIK string
	Start                                   time.Time
	End                                     *time.Time
	Diagnoses                               []Diagnosis
}

// Practitioner is a doctor of the facility and whether their NIK is saved. The NIK itself is never listed.
type Practitioner struct {
	UserID, Name string
	HasNIK       bool
	IHS          string
}

// KYCChallenge is the code SATUSEHAT issued for a patient's identity verification; it shows in the patient's SATUSEHAT Mobile app.
type KYCChallenge struct {
	IHS, Code string
	Expires   time.Time
}

// Location is the facility's place at SATUSEHAT.
type Location struct{ ID, Name string }

// Diagnosis is an ICD-10 coded diagnosis of a visit.
type Diagnosis struct{ ID, Code string }

// Store is the persistence port.
type Store interface {
	Connection(ctx context.Context, facilityID string) (Connection, []byte, error)
	SaveConnection(ctx context.Context, c Connection, secretEnc []byte, actorID string) error
	RecordCheck(ctx context.Context, facilityID string, ok bool, at time.Time) error
	// Enqueue adds the finished visits of facilities with an enabled connection that are not in the outbox yet.
	Enqueue(ctx context.Context, facilityID string, limit int) (int, error)
	// Claim leases up to limit due jobs (of one facility when set) for the given time; a job nobody finishes becomes due again.
	Claim(ctx context.Context, facilityID string, limit int, lease time.Duration) ([]Job, error)
	Visit(ctx context.Context, facilityID, appointmentID string) (Visit, error)
	IHS(ctx context.Context, facilityID, patientID string) (string, error)
	SaveIHS(ctx context.Context, facilityID, patientID, ihs string) error
	MarkSent(ctx context.Context, jobID, encounterIHS string) error
	MarkRetry(ctx context.Context, jobID, code string, after time.Duration) error
	MarkFailed(ctx context.Context, jobID, code string) error
	QueueCounts(ctx context.Context, facilityID string) (Queue, error)
	Failures(ctx context.Context, facilityID string, limit int) ([]Failure, error)
	// RecentSent lists the latest accepted visits, newest first.
	RecentSent(ctx context.Context, facilityID string, limit int) ([]Sent, error)
	RetryFailed(ctx context.Context, facilityID string) (int, error)
	// Practitioners lists the doctors of the facility.
	Practitioners(ctx context.Context, facilityID string) ([]Practitioner, error)
	// SavePractitionerNIK stores the sealed NIK of a doctor of the facility (ErrNotFound for anyone else) and forgets the cached IHS number.
	SavePractitionerNIK(ctx context.Context, facilityID, userID string, nikEnc []byte) error
	// PractitionerNIK returns the sealed NIK and the cached IHS number; ErrNotFound when no NIK is saved.
	PractitionerNIK(ctx context.Context, facilityID, userID string) ([]byte, string, error)
	SavePractitionerIHS(ctx context.Context, facilityID, userID, ihs string) error
	// Location returns the facility's name and the Location id SATUSEHAT gave it ("" before the first send).
	Location(ctx context.Context, facilityID string) (Location, error)
	SaveLocationID(ctx context.Context, facilityID, id string) error
	// PatientIdentity returns the name and NIK ("" when none) of a patient of the facility; ErrNotFound for any other.
	PatientIdentity(ctx context.Context, facilityID, patientID string) (name, nik string, err error)
	// UserName returns the name of a member of the facility; ErrNotFound for anyone else.
	UserName(ctx context.Context, facilityID, userID string) (string, error)
	SaveKYCSession(ctx context.Context, facilityID, patientID, requestedBy, ihs string, challengeEnc []byte, expires time.Time) error
	FacilitiesWithWork(ctx context.Context) ([]string, error)
}

// Gateway is the port to the national platform. Errors it returns are *GatewayError.
type Gateway interface {
	// Token proves the credentials work.
	Token(ctx context.Context, c Credentials) error
	// FindPatient returns the IHS number of the person with the NIK, or a GatewayError with CodePatientNotFound.
	FindPatient(ctx context.Context, c Credentials, nik string) (string, error)
	// FindPractitioner returns the IHS number of the practitioner with the NIK, or a GatewayError with CodePractitionerNotFound.
	FindPractitioner(ctx context.Context, c Credentials, nik string) (string, error)
	// CreateLocation registers the facility's Location (identified by key) and returns its id.
	CreateLocation(ctx context.Context, c Credentials, key, name string) (string, error)
	// KYCChallenge asks SATUSEHAT for a verification code for the person with this NIK and name.
	KYCChallenge(ctx context.Context, c Credentials, nik, name string) (KYCChallenge, error)
	// KYCValidationURL returns the page of the platform's verification web, to be embedded for the operator named by agentName and agentNIK.
	KYCValidationURL(ctx context.Context, c Credentials, agentName, agentNIK string) (string, error)
	// Submit posts a FHIR transaction bundle and returns the id of the Encounter it created.
	Submit(ctx context.Context, c Credentials, bundle map[string]any) (string, error)
}

// GatewayError is a failure talking to SATUSEHAT. Retryable errors are worth trying again later.
type GatewayError struct {
	Code      string
	Retryable bool
}

func (e *GatewayError) Error() string { return "satusehat: " + e.Code }
