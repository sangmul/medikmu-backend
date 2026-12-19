// Package domain holds the notifications types and ports. No HTTP or SQL here.
package domain

import (
	"context"
	"errors"
	"time"
)

// Kinds. Staff (web) kinds belong to a facility; patient (app) kinds have no facility. "system" is shared.
const (
	KindAbnormalLab        = "abnormal_lab"
	KindAppointmentRequest = "appointment_request"
	KindMessage            = "message"
	KindSecurityAlert      = "security_alert"
	KindDocument           = "document"
	KindBilling            = "billing"
	KindSystem             = "system"

	KindVisit    = "visit"
	KindLab      = "lab"
	KindMedicine = "medicine"
	KindVaccine  = "vaccine"
	KindChat     = "chat"
	KindKIA      = "kia"
)

// StaffKinds and PatientKinds list the kinds each audience can receive.
var (
	StaffKinds = map[string]bool{KindAbnormalLab: true, KindAppointmentRequest: true, KindMessage: true, KindSecurityAlert: true,
		KindDocument: true, KindBilling: true, KindSystem: true}
	PatientKinds = map[string]bool{KindVisit: true, KindLab: true, KindMedicine: true, KindVaccine: true, KindChat: true, KindKIA: true, KindSystem: true}
)

// TargetTypes are the resources a patient notification can open.
var TargetTypes = map[string]bool{"booking": true, "lab_result": true, "prescription": true, "conversation": true,
	"kia_vaccines": true, "kia_growth": true, "kia_antenatal": true, "system": true}

// Limits.
const (
	DefaultLimit = 20
	MaxLimit     = 100
	MaxReadIDs   = 100
	Retention    = 90 * 24 * time.Hour
)

var (
	ErrForbidden            = errors.New("forbidden")
	ErrFamilyMemberNotFound = errors.New("family member not found")
	ErrNotFound             = errors.New("not found")
)

// ValidationError lists invalid fields (name -> reason). Code overrides the API error code (default validation_failed).
type ValidationError struct {
	Fields map[string]string
	Code   string
}

func (e *ValidationError) Error() string { return "validation failed" }

// Event is what producer modules hand to Notify. Data holds IDs, counts and enums only; text is rendered at read time.
type Event struct {
	UserID         string
	FacilityID     string // empty for a patient-app notification
	Kind           string
	Data           map[string]any
	DedupeKey      string // repeats collapse into one row updated in place
	FamilyMemberID string
	TargetType     string
	TargetID       string
}

// Notification is a stored notification.
type Notification struct {
	ID             string
	UserID         string
	FacilityID     string
	Kind           string
	Data           map[string]any
	DedupeKey      string
	FamilyMemberID string
	TargetType     string
	TargetID       string
	ReadAt         *time.Time
	CreatedAt      time.Time
}

// Scope says whose notifications a call may touch: the user's own, in one facility or in the personal context.
type Scope struct {
	UserID     string
	FacilityID string // empty: personal (patient app) context
}

// ListFilter narrows a list.
type ListFilter struct {
	UnreadOnly bool
	Kind       string // patient category
	Since      time.Time
}

// Cursor is the keyset position: older than (At, ID) comes next.
type Cursor struct {
	At time.Time
	ID string
}

// StaffPrefs are the web toggles (per user, all facilities).
type StaffPrefs struct {
	AppointmentRequests bool
	AbnormalLabs        bool
	Messages            bool
	DailySummary        bool
}

// DefaultStaffPrefs are used until the user saves.
func DefaultStaffPrefs() StaffPrefs {
	return StaffPrefs{AppointmentRequests: true, AbnormalLabs: true, Messages: true}
}

// CategoryPref is one patient category's setting. LeadMinutes is used by medicine only.
type CategoryPref struct {
	Push        bool
	LeadMinutes int
}

// PatientCategories is the fixed set of categories in patient preferences.
var PatientCategories = []string{KindVisit, KindLab, KindMedicine, KindVaccine, KindChat, KindKIA, KindSystem}

// PatientPrefs are the patient app settings.
type PatientPrefs struct {
	Push, SMS, Email bool
	Categories       map[string]CategoryPref
	QuietEnabled     bool
	QuietFrom        string // HH:MM in the device's timezone
	QuietTo          string
}

// DefaultPatientPrefs are used until the user saves.
func DefaultPatientPrefs() PatientPrefs {
	p := PatientPrefs{Push: true, Categories: map[string]CategoryPref{}, QuietEnabled: true, QuietFrom: "22:00", QuietTo: "06:00"}
	for _, c := range PatientCategories {
		p.Categories[c] = CategoryPref{Push: true}
	}
	p.Categories[KindMedicine] = CategoryPref{Push: true, LeadMinutes: 10}
	return p
}

// Device is a registered push endpoint.
type Device struct {
	ID         string
	UserID     string
	DeviceID   string // client-chosen, stable per install; may be empty (web)
	Platform   string
	Token      string
	DeviceName string
	AppVersion string
	Locale     string
	Timezone   string
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// Store is the persistence port. Every notification query filters by the scope's user and facility.
type Store interface {
	// Upsert inserts the notification, or updates the existing row with the same (user, dedupe key) in place and
	// marks it unread again.
	Upsert(ctx context.Context, n Notification) (Notification, error)
	List(ctx context.Context, sc Scope, f ListFilter, after *Cursor, limit int) ([]Notification, error)
	UnreadCount(ctx context.Context, sc Scope, since time.Time) (int, error)
	// MarkRead marks the given ids (or everything when all) read and returns how many changed. Idempotent.
	MarkRead(ctx context.Context, sc Scope, ids []string, all bool, since time.Time) (int, error)
	// Purge deletes notifications created before the cutoff.
	Purge(ctx context.Context, before time.Time) (int, error)

	StaffPrefs(ctx context.Context, userID string) (StaffPrefs, bool, error)
	SaveStaffPrefs(ctx context.Context, userID string, p StaffPrefs) error
	PatientPrefs(ctx context.Context, userID string) (PatientPrefs, bool, error)
	SavePatientPrefs(ctx context.Context, userID string, p PatientPrefs) error

	// UpsertDevice registers the device; a token seen under another user or device moves to this one.
	UpsertDevice(ctx context.Context, d Device) (dev Device, created bool, err error)
	// DeleteDevice removes the user's own device by registration id or client device id. Unknown is not an error.
	DeleteDevice(ctx context.Context, userID, idOrDeviceID string) error
	Devices(ctx context.Context, userID string) ([]Device, error)
	// RemoveToken deletes a device whose token the provider rejected.
	RemoveToken(ctx context.Context, token string) error
	// RecipientEmail returns the user's e-mail ("" when unknown).
	RecipientEmail(ctx context.Context, userID string) (string, error)
}

// Events lets the realtime gateway (#37) tell an online user that a notification arrived. It carries the id, the kind and the
// generic title only: never the data of the notification.
type Events interface {
	Created(userID, id, kind, title string)
}
