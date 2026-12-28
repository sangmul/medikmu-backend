// Package domain holds the facilities module's types, errors and storage port: facilities (tenants),
// their team (memberships) and staff invites. No HTTP or SQL here.
package domain

import (
	"context"
	"errors"
	"time"
)

// Facility kinds.
const (
	KindSoloDoctor = "solo_doctor"
	KindClinic     = "clinic"
	KindHospital   = "hospital"
	KindPharmacy   = "pharmacy"
)

// Clinic classes. A "bersama" (shared practice) clinic has no in-house pharmacy or operating permit.
const (
	ClassBersama = "bersama"
	ClassPratama = "pratama"
	ClassUtama   = "utama"
)

// Verification statuses, set by platform staff.
const (
	VerificationPending  = "pending"
	VerificationVerified = "verified"
	VerificationRejected = "rejected"
)

// Roles are the strings carried in the access token. Kept local so this module does not import auth.
const (
	RoleAdmin      = "admin"
	RoleDoctor     = "doctor"
	RoleNurse      = "nurse"
	RolePharmacist = "pharmacist"
	RoleFinance    = "finance"
	RoleStaff      = "staff"
)

// ValidRole reports whether r is a known facility role.
func ValidRole(r string) bool {
	switch r {
	case RoleAdmin, RoleDoctor, RoleNurse, RolePharmacist, RoleFinance, RoleStaff:
		return true
	}
	return false
}

// DefaultTimezone is the per-facility timezone until an admin changes it.
const DefaultTimezone = "Asia/Jakarta"

// MaxFacilitiesPerUser caps how many facilities one account may create (abuse guard).
const MaxFacilitiesPerUser = 5

// Facility is a tenant: a solo doctor, clinic, hospital or pharmacy.
type Facility struct {
	ID        string
	Name      string
	Kind      string
	Phone     string
	Address   string
	CreatedBy string
	CreatedAt time.Time
	UpdatedAt time.Time

	ClinicClass           string // clinics only
	Email                 string
	City                  string
	PostalCode            string
	OperatingPermitNumber string
	PICName               string
	PICSIPNumber          string
	Services              []string
	Specialties           []string // utama clinics only
	FacilityCode          string   // hospitals
	HospitalClass         string
	Beds                  int
	Departments           []string
	AdminContactName      string
	AdminContactEmail     string
	SIANumber             string // pharmacies
	APJName               string
	LogoFileID            string
	VerificationStatus    string
	Documents             []Document
	Timezone              string // IANA name, default Asia/Jakarta
	LogoURL               string // short-lived signed URL, filled by the service; never stored
}

// Document links an uploaded file to a facility (permit, SIA...).
type Document struct {
	Kind   string
	FileID string
}

// Settings are per-facility switches. Zero value is not the default: use DefaultSettings.
type Settings struct {
	PharmacyBilling    string // separate | combined
	PharmacistRequired bool
	// AcceptsPrescriptions makes a pharmacy facility appear in the "Send to" list of clinics (#24). Pharmacies only.
	AcceptsPrescriptions bool
	AcceptedPayments     PaymentMethods
	UpdatedAt            time.Time
}

// SettingsPatch is a partial update of Settings: a nil field keeps the stored value.
type SettingsPatch struct {
	PharmacyBilling                                *string
	PharmacistRequired, AcceptsPrescriptions       *bool
	PayCash, PayQRIS, PayCard, PayBPJS, PayInsured *bool
}

// Empty reports whether the patch changes nothing.
func (p SettingsPatch) Empty() bool {
	return p == SettingsPatch{}
}

// Apply returns cur with the patch applied.
func (p SettingsPatch) Apply(cur Settings) Settings {
	if p.PharmacyBilling != nil {
		cur.PharmacyBilling = *p.PharmacyBilling
	}
	set := func(dst *bool, v *bool) {
		if v != nil {
			*dst = *v
		}
	}
	set(&cur.PharmacistRequired, p.PharmacistRequired)
	set(&cur.AcceptsPrescriptions, p.AcceptsPrescriptions)
	set(&cur.AcceptedPayments.Cash, p.PayCash)
	set(&cur.AcceptedPayments.QRIS, p.PayQRIS)
	set(&cur.AcceptedPayments.Card, p.PayCard)
	set(&cur.AcceptedPayments.BPJS, p.PayBPJS)
	set(&cur.AcceptedPayments.Insurance, p.PayInsured)
	return cur
}

// PaymentMethods says which payment methods the facility accepts.
type PaymentMethods struct {
	Cash, QRIS, Card, BPJS, Insurance bool
}

// Any reports whether at least one method is on.
func (p PaymentMethods) Any() bool { return p.Cash || p.QRIS || p.Card || p.BPJS || p.Insurance }

// DefaultSettings are used until an admin saves settings.
func DefaultSettings() Settings {
	return Settings{PharmacyBilling: "separate", AcceptedPayments: PaymentMethods{Cash: true, QRIS: true, Card: true, BPJS: true}}
}

// Credentials are a practitioner's professional registrations (all optional).
type Credentials struct {
	STRNumber  string
	STRExpiry  string // YYYY-MM-DD or empty
	SIPNumber  string
	SIPExpiry  string
	STRANumber string
	SIPANumber string
	SIPAExpiry string
}

// Member is a staff member of a facility.
type Member struct {
	UserID   string
	FullName string
	Email    string
	Role     string   // the primary role: admin when held
	Roles    []string // every role held; two only for the owner of a solo practice (admin and doctor)
	JoinedAt time.Time
}

// Invite lets a person join a facility with a role. The token itself is never stored, only its hash.
type Invite struct {
	ID         string
	FacilityID string
	Email      string
	Role       string
	TokenHash  string
	InvitedBy  string
	ExpiresAt  time.Time
	CreatedAt  time.Time
}

// Sentinel errors.
var (
	ErrNotFound      = errors.New("not found")
	ErrForbidden     = errors.New("forbidden")
	ErrLimitReached  = errors.New("facility limit reached")
	ErrLastAdmin     = errors.New("cannot remove the last admin")
	ErrAlreadyMember = errors.New("already a member")
	ErrInvitePending = errors.New("an invite is already pending for this email")
	// ErrInviteInvalid is deliberately vague (unknown, used, revoked, expired, or for another email)
	// so a token cannot be probed.
	ErrInviteInvalid = errors.New("invite invalid")
	// ErrInviteNotFound / ErrInviteNotPending are for resend: unknown (or another facility's) vs accepted/revoked.
	ErrFileNotFound     = errors.New("file not found") // a file id that is not a ready file of the caller
	ErrNotApplicable    = errors.New("setting not applicable to this facility")
	ErrInviteNotFound   = errors.New("invite not found")
	ErrInviteNotPending = errors.New("invite is not pending")
	ErrResendLimit      = errors.New("too many resends")
)

// MaxInviteResends is how many times an invite can be re-sent per ResendWindow.
const (
	MaxInviteResends = 3
	ResendWindow     = 24 * time.Hour
)

// ValidationError lists invalid fields (field name -> reason). Code overrides the API error code
// (default validation_failed), e.g. immutable_field, not_applicable, no_payment_method.
type ValidationError struct {
	Fields map[string]string
	Code   string
}

func (e *ValidationError) Error() string { return "validation failed" }

// Store is the persistence port.
type Store interface {
	// CreateFacility inserts f and makes f.CreatedBy its admin, atomically. ErrLimitReached when the
	// creator already owns MaxFacilitiesPerUser facilities.
	CreateFacility(ctx context.Context, f Facility) (Facility, error)
	FacilityByID(ctx context.Context, id string) (Facility, error)
	// UpdateFacility writes the editable profile fields of f (see the service for which). Kind, class, creator
	// and verification status are never changed here.
	UpdateFacility(ctx context.Context, f Facility) (Facility, error)
	// AddDocuments links documents to a facility (idempotent per file).
	AddDocuments(ctx context.Context, facilityID string, docs []Document) error

	// Settings returns the saved settings, or ok=false when never saved.
	Settings(ctx context.Context, facilityID string) (s Settings, ok bool, err error)
	SaveSettings(ctx context.Context, facilityID, updatedBy string, s Settings) (Settings, error)

	// SaveCredentials upserts the user's credentials; empty fields keep their stored value.
	SaveCredentials(ctx context.Context, userID string, c Credentials) error

	Members(ctx context.Context, facilityID string) ([]Member, error)
	// RemoveMember deletes the membership. ErrNotFound, or ErrLastAdmin if it would leave no admin.
	RemoveMember(ctx context.Context, facilityID, userID string) error

	// CreateInvite stores a new pending invite. ErrAlreadyMember (that email is already on the team)
	// or ErrInvitePending (one pending invite per email).
	CreateInvite(ctx context.Context, inv Invite) (Invite, error)
	// PendingInvites returns invites that are not accepted, revoked or expired at now.
	PendingInvites(ctx context.Context, facilityID string, now time.Time) ([]Invite, error)
	RevokeInvite(ctx context.Context, facilityID, id string, at time.Time) error
	// RotateInvite replaces the token hash and expiry of an invite that is not accepted or revoked, and records
	// the resend, atomically. ErrInviteNotFound, ErrInviteNotPending, or ErrResendLimit when MaxInviteResends
	// resends already happened within ResendWindow before `at`.
	RotateInvite(ctx context.Context, facilityID, id, newTokenHash string, expiresAt, at time.Time) (Invite, error)
	InviteByHash(ctx context.Context, tokenHash string) (Invite, error)
	// PendingInviteByHash is InviteByHash restricted to an invite that is not accepted, revoked or expired at now;
	// anything else is ErrNotFound.
	PendingInviteByHash(ctx context.Context, tokenHash string, now time.Time) (Invite, error)
	// AcceptInvite atomically consumes the invite (ErrInviteInvalid if it is no longer pending at `at`)
	// and adds the membership (ErrAlreadyMember).
	AcceptInvite(ctx context.Context, inviteID, userID string, at time.Time) (Invite, error)

	UserEmail(ctx context.Context, userID string) (string, error)
}
