// Package domain holds the settings module's types, errors and storage port: the practitioner profile, waiting-room
// call settings and connected apps. It has no HTTP or SQL dependencies.
package domain

import (
	"context"
	"errors"
	"time"
)

// Roles that may use each area (the auth module's role names).
const (
	RoleAdmin      = "admin"
	RoleDoctor     = "doctor"
	RoleNurse      = "nurse"
	RolePharmacist = "pharmacist"
	RoleStaff      = "staff"
)

// Errors. Handlers map them to HTTP statuses.
var (
	ErrForbidden           = errors.New("forbidden")
	ErrFileNotFound        = errors.New("file not found")
	ErrIntegrationNotFound = errors.New("integration not found")
	ErrIntegrationClosed   = errors.New("integration is not available yet")
)

// ValidationError lists invalid fields (field -> reason). Code overrides the API error code (default validation_failed).
type ValidationError struct {
	Fields map[string]string
	Code   string
}

func (e *ValidationError) Error() string { return "validation failed" }

// Opt is a value in a partial update: not Set keeps the stored value, Set with Value "" clears it.
type Opt struct {
	Set   bool
	Value string
}

// Credentials are professional registrations; "" means none. Dates are YYYY-MM-DD.
type Credentials struct {
	STRNumber, STRExpiry   string
	SIPNumber, SIPExpiry   string
	STRANumber, STRAExpiry string
	SIPANumber, SIPAExpiry string
}

// CredentialsPatch is a partial update of Credentials.
type CredentialsPatch struct {
	STRNumber, STRExpiry   Opt
	SIPNumber, SIPExpiry   Opt
	STRANumber, STRAExpiry Opt
	SIPANumber, SIPAExpiry Opt
}

// Apply returns c with the patch applied.
func (p CredentialsPatch) Apply(c Credentials) Credentials {
	set := func(dst *string, o Opt) {
		if o.Set {
			*dst = o.Value
		}
	}
	set(&c.STRNumber, p.STRNumber)
	set(&c.STRExpiry, p.STRExpiry)
	set(&c.SIPNumber, p.SIPNumber)
	set(&c.SIPExpiry, p.SIPExpiry)
	set(&c.STRANumber, p.STRANumber)
	set(&c.STRAExpiry, p.STRAExpiry)
	set(&c.SIPANumber, p.SIPANumber)
	set(&c.SIPAExpiry, p.SIPAExpiry)
	return c
}

// NumbersChanged reports whether a licence number differs between a and b (expiry dates do not count).
func NumbersChanged(a, b Credentials) bool {
	return a.STRNumber != b.STRNumber || a.SIPNumber != b.SIPNumber || a.STRANumber != b.STRANumber || a.SIPANumber != b.SIPANumber
}

// Practitioner is the stored professional profile of a person.
type Practitioner struct {
	Specialty, Title, Bio string
	PhotoFileID           string // empty: no photo
	Credentials           Credentials
	LicenceVerifiedAt     *time.Time
}

// ProfileUpdate is a PUT /me/practitioner.
type ProfileUpdate struct {
	Specialty, Title, Bio string
	Photo                 Opt
	Credentials           CredentialsPatch
}

// CallSettings configure the waiting-room call of one user in one facility.
type CallSettings struct {
	Speech, Screen, Room string
	Repeat               int
	Rate                 float64
	Voice                string
}

// DefaultCallSettings apply until the user saves (Indonesian, as spoken in the waiting room).
func DefaultCallSettings() CallSettings {
	return CallSettings{
		Speech: "Pasien atas nama {nama}, silakan masuk ke {ruang}, {dokter}.",
		Screen: "Silakan masuk ke {ruang}, {dokter}",
		Room:   "Ruang Praktik", Repeat: 2, Rate: 0.9,
	}
}

// Connection is the stored state of one app. UserID is empty for a facility-scope connection.
type Connection struct {
	Key         string
	Connected   bool
	ConnectedAt *time.Time
}

// Store is the persistence port implemented by internal/settings/store.
type Store interface {
	// Practitioner returns the stored profile; a person without one gets the zero value.
	Practitioner(ctx context.Context, userID string) (Practitioner, error)
	// SavePractitioner applies the update in one transaction. When a licence number changes the verification is cleared
	// and licenceChanged is true.
	SavePractitioner(ctx context.Context, userID string, u ProfileUpdate) (p Practitioner, licenceChanged bool, err error)

	// CallSettings returns the saved settings; found is false when none were saved.
	CallSettings(ctx context.Context, userID, facilityID string) (s CallSettings, found bool, err error)
	SaveCallSettings(ctx context.Context, userID, facilityID string, s CallSettings) error
	DeleteCallSettings(ctx context.Context, userID, facilityID string) error

	// Connections lists the facility-scope connections of the facility and the user-scope ones of the user in it.
	Connections(ctx context.Context, facilityID, userID string) (facility, user []Connection, err error)
	// SetConnection stores the state of an app. userID is "" for a facility-scope app.
	SetConnection(ctx context.Context, facilityID, userID, key string, connected bool, by string, at time.Time) (Connection, error)
}
