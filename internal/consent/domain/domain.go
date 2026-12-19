// Package domain holds the consent module's types, rules and ports. No HTTP or SQL here.
package domain

import (
	"context"
	"errors"
	"time"
)

// Consent types.
const (
	TypeTreatment    = "treatment"
	TypeDataSharing  = "data_sharing"
	TypeImmunization = "immunization"
	TypeProcedure    = "procedure"
	TypeTelemedicine = "telemedicine"
)

// Template is the wording read out for one type.
type Template struct{ Type, Label, Text string }

// Templates are server-owned so legal can change the wording; a consent keeps a copy of the text it used.
var Templates = []Template{
	{TypeTreatment, "General treatment", "I agree to be examined and treated at this clinic."},
	{TypeDataSharing, "Sharing records with another facility", "I agree that my records may be shared with the facility treating me, for my care only."},
	{TypeImmunization, "Immunization", "I agree to the vaccine being given, and I was told about common reactions."},
	{TypeProcedure, "Procedure or surgery (informed consent)", "The procedure, its risks and the alternatives were explained to me, and I agree."},
	{TypeTelemedicine, "Video or chat visit", "I agree to be seen by video or chat, and I understand its limits."},
}

// TemplateFor returns the template of a type.
func TemplateFor(t string) (Template, bool) {
	for _, x := range Templates {
		if x.Type == t {
			return x, true
		}
	}
	return Template{}, false
}

// Relations of the person who gives the consent to the patient.
var Relations = []string{"Patient", "Parent", "Guardian", "Spouse", "Other"}

// Statuses of the register filter.
const (
	StatusActive    = "active"
	StatusWithdrawn = "withdrawn"
	StatusExpired   = "expired"
	// StatusInactive is the store-level filter behind active=false: withdrawn or expired.
	StatusInactive = "inactive"
)

// Person is a user shown by name.
type Person struct{ ID, Name string }

// Withdrawal is the record of a withdrawn consent.
type Withdrawal struct {
	At     time.Time
	By     string
	Reason string
}

// Consent is one recorded consent. Date and Until are YYYY-MM-DD (Asia/Jakarta days).
type Consent struct {
	ID, FacilityID, PatientID, Type string
	Scope                           string
	GivenBy, Relation, Statement    string
	Signature, Witness              string
	Date, Until                     string
	At                              time.Time
	RecordedBy                      Person
	Withdrawn                       *Withdrawal
	PatientName                     string // only in the register
}

// Active reports whether the consent counts today: not withdrawn and not past its end day.
func (c Consent) Active(today string) bool {
	return c.Withdrawn == nil && (c.Until == "" || c.Until >= today)
}

// Sentinel errors.
var (
	ErrForbidden        = errors.New("forbidden")
	ErrNotFound         = errors.New("consent not found")
	ErrPatientNotFound  = errors.New("patient not found")
	ErrAlreadyWithdrawn = errors.New("consent already withdrawn")
	ErrBadCursor        = errors.New("bad cursor")
)

// ValidationError lists invalid fields (field name -> reason).
type ValidationError struct{ Fields map[string]string }

func (e *ValidationError) Error() string { return "validation failed" }

// Filter selects consents. Zero fields do not filter. Today is the Asia/Jakarta day used for active and expired.
type Filter struct {
	PatientID, Type, Status, From, To, Query string
	Today                                    string
	Limit                                    int
	Cursor                                   string
}

// Page is a page of consents.
type Page struct {
	Consents []Consent
	Next     string
}

// Store persists consents. Every query filters by facility_id.
type Store interface {
	Insert(ctx context.Context, c Consent) (Consent, error)
	ByID(ctx context.Context, facilityID, id string) (Consent, error)
	List(ctx context.Context, facilityID string, f Filter) (Page, error)
	// ActiveByType returns the latest active consent of each type for a patient.
	ActiveByType(ctx context.Context, facilityID, patientID, today string) (map[string]Consent, error)
	// Withdraw sets the withdrawal once; ErrAlreadyWithdrawn when set, ErrNotFound when the consent is not the facility's.
	Withdraw(ctx context.Context, facilityID, id, userID, reason string, at time.Time) (Consent, error)
}

// Patients is the port to the patients module, asked as the caller (so its own role and facility rules and its audit apply).
type Patients interface {
	// Name returns the patient's full name; ErrPatientNotFound for another facility's patient.
	Name(ctx context.Context, facilityID, role, userID, patientID string) (string, error)
}
