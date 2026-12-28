// Package service implements facility, team and invite use cases. Authorization (role + facility) and
// auditing happen here, never only in the HTTP layer.
package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/mail"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/facilities/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/mailer"
)

// InviteTTL is how long an invite stays valid.
const InviteTTL = 7 * 24 * time.Hour

var (
	uuidRe     = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	nonDigits  = regexp.MustCompile(`\D`)
	phoneChars = regexp.MustCompile(`^[+\d\s().-]*$`)
)

// Service holds the facilities use cases.
type Service struct {
	store      domain.Store
	audit      audit.Recorder
	now        func() time.Time
	mail       mailer.Mailer // nil: invites are not e-mailed
	webBaseURL string
	files      Files // nil: documents and logos are not available
}

// Option customizes a Service.
type Option func(*Service)

// WithMailer e-mails invites, linking to {webBaseURL}/join?token=...
func WithMailer(m mailer.Mailer, webBaseURL string) Option {
	return func(s *Service) { s.mail, s.webBaseURL = m, strings.TrimRight(webBaseURL, "/") }
}

// WithClock overrides the clock (tests).
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// New builds a Service.
func New(store domain.Store, rec audit.Recorder, opts ...Option) *Service {
	s := &Service{store: store, audit: rec, now: time.Now}
	for _, o := range opts {
		o(s)
	}
	return s
}

// Files is what this module needs from the files module. cmd/api adapts the files service to it, so facilities
// never imports another module. File ids that are not the caller's ready file of the right purpose come back as
// domain.ErrFileNotFound.
type Files interface {
	CheckAttachable(ctx context.Context, ownerUserID, facilityID, purpose string, fileIDs []string) error
	AttachToFacility(ctx context.Context, ownerUserID, facilityID, purpose string, fileIDs []string) error
	DownloadURL(ctx context.Context, who authctx.Principal, fileID string) (string, error)
}

// File purposes this module attaches (kept local so it does not import the files module).
const (
	purposeDocument = "permit_document"
	purposeLogo     = "facility_logo"
)

// WithFiles enables documents and the logo.
func WithFiles(f Files) Option { return func(s *Service) { s.files = f } }

// FacilityInput is the writable part of a facility. On update only the profile fields below Kind are used.
type FacilityInput struct {
	Name        string
	Kind        string // create; on update it may be repeated but not changed
	ClinicClass string // create; on update it may be repeated but not changed
	Phone       string
	Email       string
	Address     string
	City        string
	PostalCode  string

	OperatingPermitNumber string
	PICName               string
	PICSIPNumber          string
	Services              []string
	LogoFileID            string // update: empty removes the logo
	Timezone              string // update: IANA name; empty keeps the current one

	// Create only.
	Specialties       []string // on update: nil keeps the stored list, an empty slice clears it
	FacilityCode      string
	HospitalClass     string // on update: empty keeps the stored class
	Beds              int
	BedsSet           bool // on update: Beds was sent (0 is a valid count); otherwise the stored count stays
	Departments       []string
	AdminContactName  string
	AdminContactEmail string
	SIANumber         string
	APJName           string
	Documents         []domain.Document
}

// CreateFacility makes the caller the admin of a new facility. No active facility is needed:
// this is how a doctor, clinic or pharmacy starts. The caller then calls switch-facility to work inside it.
func (s *Service) CreateFacility(ctx context.Context, who authctx.Principal, in FacilityInput) (domain.Facility, error) {
	if who.UserID == "" {
		return domain.Facility{}, domain.ErrForbidden
	}
	f, err := validateCreate(in)
	if err != nil {
		return domain.Facility{}, err
	}
	f.CreatedBy = who.UserID
	docIDs := make([]string, len(in.Documents))
	for i, d := range in.Documents {
		docIDs[i] = d.FileID
	}
	if len(docIDs) > 0 {
		if s.files == nil {
			return domain.Facility{}, domain.ErrFileNotFound
		}
		if err := s.files.CheckAttachable(ctx, who.UserID, "", purposeDocument, docIDs); err != nil {
			return domain.Facility{}, err
		}
	}
	created, err := s.store.CreateFacility(ctx, f)
	if err != nil {
		return domain.Facility{}, err
	}
	if len(docIDs) > 0 {
		if err := s.files.AttachToFacility(ctx, who.UserID, created.ID, purposeDocument, docIDs); err != nil {
			return domain.Facility{}, fmt.Errorf("attach documents to new facility %s: %w", created.ID, err)
		}
		if err := s.store.AddDocuments(ctx, created.ID, in.Documents); err != nil {
			return domain.Facility{}, err
		}
	}
	if err := s.record(ctx, audit.Entry{FacilityID: created.ID, ActorID: who.UserID, Action: "facility.create", Resource: "facility", ResourceID: created.ID}); err != nil {
		return domain.Facility{}, err
	}
	return s.view(ctx, who, created.ID)
}

// Current returns the caller's active facility. Any staff role.
func (s *Service) Current(ctx context.Context, who authctx.Principal) (domain.Facility, error) {
	if !who.HasFacility() || !domain.ValidRole(who.Role) {
		return domain.Facility{}, domain.ErrForbidden
	}
	return s.view(ctx, who, who.FacilityID)
}

// view loads a facility and adds a signed logo URL when it has a logo.
func (s *Service) view(ctx context.Context, who authctx.Principal, id string) (domain.Facility, error) {
	f, err := s.store.FacilityByID(ctx, id)
	if err != nil {
		return domain.Facility{}, err
	}
	if f.LogoFileID != "" && s.files != nil && who.FacilityID == f.ID {
		if url, err := s.files.DownloadURL(ctx, who, f.LogoFileID); err == nil {
			f.LogoURL = url
		}
	}
	return f, nil
}

// UpdateCurrent edits the active facility's profile. Admin only; the kind and clinic class cannot change.
func (s *Service) UpdateCurrent(ctx context.Context, who authctx.Principal, in FacilityInput) (domain.Facility, error) {
	if !who.HasFacility() || who.Role != domain.RoleAdmin {
		return domain.Facility{}, domain.ErrForbidden
	}
	cur, err := s.store.FacilityByID(ctx, who.FacilityID)
	if err != nil {
		return domain.Facility{}, err
	}
	f, err := validateUpdate(in, cur)
	if err != nil {
		return domain.Facility{}, err
	}
	f.ID = who.FacilityID
	if f.LogoFileID != "" {
		// Only the caller's own ready logo upload, or the one the facility already has, can become the logo.
		if s.files == nil {
			return domain.Facility{}, domain.ErrFileNotFound
		}
		if err := s.files.AttachToFacility(ctx, who.UserID, who.FacilityID, purposeLogo, []string{f.LogoFileID}); err != nil {
			return domain.Facility{}, err
		}
	}
	if _, err := s.store.UpdateFacility(ctx, f); err != nil {
		return domain.Facility{}, err
	}
	if err := s.record(ctx, audit.Entry{FacilityID: who.FacilityID, ActorID: who.UserID, Action: "facility.update", Resource: "facility", ResourceID: who.FacilityID}); err != nil {
		return domain.Facility{}, err
	}
	return s.view(ctx, who, who.FacilityID)
}

// Settings returns the facility's settings (defaults until an admin saves them). Any staff role.
func (s *Service) Settings(ctx context.Context, who authctx.Principal) (domain.Settings, error) {
	if !who.HasFacility() || !domain.ValidRole(who.Role) {
		return domain.Settings{}, domain.ErrForbidden
	}
	st, ok, err := s.store.Settings(ctx, who.FacilityID)
	if err != nil {
		return domain.Settings{}, err
	}
	if !ok {
		return domain.DefaultSettings(), nil
	}
	return st, nil
}

// UpdateSettings replaces the facility's settings. Admin only; audited.
func (s *Service) UpdateSettings(ctx context.Context, who authctx.Principal, in domain.Settings) (domain.Settings, error) {
	if !s.isAdmin(who) {
		return domain.Settings{}, domain.ErrForbidden
	}
	return s.saveSettings(ctx, who, in)
}

// PatchSettings changes only the settings the patch carries and validates the result exactly like UpdateSettings.
// Admin only; audited.
func (s *Service) PatchSettings(ctx context.Context, who authctx.Principal, p domain.SettingsPatch) (domain.Settings, error) {
	if !s.isAdmin(who) {
		return domain.Settings{}, domain.ErrForbidden
	}
	if p.Empty() {
		return domain.Settings{}, &domain.ValidationError{Fields: map[string]string{"body": "kirim minimal satu pengaturan"}}
	}
	cur, ok, err := s.store.Settings(ctx, who.FacilityID)
	if err != nil {
		return domain.Settings{}, err
	}
	if !ok {
		cur = domain.DefaultSettings()
	}
	return s.saveSettings(ctx, who, p.Apply(cur))
}

func (s *Service) saveSettings(ctx context.Context, who authctx.Principal, in domain.Settings) (domain.Settings, error) {
	fac, err := s.store.FacilityByID(ctx, who.FacilityID)
	if err != nil {
		return domain.Settings{}, err
	}
	switch in.PharmacyBilling {
	case "separate":
	case "combined":
		if fac.Kind != domain.KindClinic || fac.ClinicClass == domain.ClassBersama {
			return domain.Settings{}, &domain.ValidationError{Code: "not_applicable",
				Fields: map[string]string{"pharmacy_billing": "hanya berlaku untuk klinik dengan apotek di tempat"}}
		}
	default:
		return domain.Settings{}, &domain.ValidationError{Fields: map[string]string{"pharmacy_billing": "pilih separate atau combined"}}
	}
	if in.AcceptsPrescriptions && fac.Kind != domain.KindPharmacy {
		return domain.Settings{}, &domain.ValidationError{Code: "not_applicable",
			Fields: map[string]string{"accepts_prescriptions": "hanya berlaku untuk apotek"}}
	}
	if !in.AcceptedPayments.Any() {
		return domain.Settings{}, &domain.ValidationError{Code: "no_payment_method",
			Fields: map[string]string{"accepted_payments": "aktifkan minimal satu metode pembayaran"}}
	}
	saved, err := s.store.SaveSettings(ctx, who.FacilityID, who.UserID, in)
	if err != nil {
		return domain.Settings{}, err
	}
	if err := s.record(ctx, audit.Entry{FacilityID: who.FacilityID, ActorID: who.UserID, Action: "facility.settings.update", Resource: "facility", ResourceID: who.FacilityID}); err != nil {
		return domain.Settings{}, err
	}
	return saved, nil
}

// Team lists the active facility's members. Admin only (it exposes staff emails).
func (s *Service) Team(ctx context.Context, who authctx.Principal) ([]domain.Member, error) {
	if !s.isAdmin(who) {
		return nil, domain.ErrForbidden
	}
	return s.store.Members(ctx, who.FacilityID)
}

// AdminIDs returns the user ids of a facility's admins. It is for trusted in-process callers (cmd/api adapters that notify
// admins) and does no authorization: never expose it through an endpoint.
func (s *Service) AdminIDs(ctx context.Context, facilityID string) ([]string, error) {
	members, err := s.store.Members(ctx, facilityID)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, m := range members {
		if m.Role == domain.RoleAdmin {
			ids = append(ids, m.UserID)
		}
	}
	return ids, nil
}

// RemoveMember removes a staff member. The last admin cannot be removed.
func (s *Service) RemoveMember(ctx context.Context, who authctx.Principal, userID string) error {
	if !s.isAdmin(who) {
		return domain.ErrForbidden
	}
	if !uuidRe.MatchString(userID) {
		return domain.ErrNotFound
	}
	if err := s.store.RemoveMember(ctx, who.FacilityID, userID); err != nil {
		return err
	}
	return s.record(ctx, audit.Entry{FacilityID: who.FacilityID, ActorID: who.UserID, Action: "team.remove", Resource: "user", ResourceID: userID})
}

// InviteResult is a created invite plus its one-time token.
type InviteResult struct {
	Invite    domain.Invite
	Token     string // shown once; only its hash is stored
	EmailSent bool   // the mailer accepted the invite e-mail
}

// Invite creates an invite for email with role and e-mails it. Admin only. The token is also returned once,
// so the admin can share it if the e-mail does not arrive.
func (s *Service) Invite(ctx context.Context, who authctx.Principal, email, role string) (InviteResult, error) {
	if !s.isAdmin(who) {
		return InviteResult{}, domain.ErrForbidden
	}
	fields := map[string]string{}
	email = strings.ToLower(strings.TrimSpace(email))
	if a, err := mail.ParseAddress(email); err != nil || a.Address != email {
		fields["email"] = "format email tidak valid"
	}
	if !domain.ValidRole(role) {
		fields["role"] = "pilih admin, doctor, nurse, pharmacist, finance, atau staff"
	}
	if len(fields) > 0 {
		return InviteResult{}, &domain.ValidationError{Fields: fields}
	}

	token, hash, err := newToken()
	if err != nil {
		return InviteResult{}, err
	}
	now := s.now()
	inv, err := s.store.CreateInvite(ctx, domain.Invite{
		FacilityID: who.FacilityID, Email: email, Role: role, TokenHash: hash,
		InvitedBy: who.UserID, ExpiresAt: now.Add(InviteTTL),
	})
	if err != nil {
		return InviteResult{}, err
	}
	if err := s.record(ctx, audit.Entry{FacilityID: who.FacilityID, ActorID: who.UserID, Action: "invite.create", Resource: "invite", ResourceID: inv.ID}); err != nil {
		return InviteResult{}, err
	}
	return InviteResult{Invite: inv, Token: token, EmailSent: s.sendInvite(ctx, who.FacilityID, inv, token)}, nil
}

// ResendInvite rotates the token of a pending invite (the old one stops working), resets its 7-day expiry and
// e-mails it again. Admin only; 3 resends per invite per day.
func (s *Service) ResendInvite(ctx context.Context, who authctx.Principal, id string) (InviteResult, error) {
	if !s.isAdmin(who) {
		return InviteResult{}, domain.ErrForbidden
	}
	if !uuidRe.MatchString(id) {
		return InviteResult{}, domain.ErrInviteNotFound
	}
	token, hash, err := newToken()
	if err != nil {
		return InviteResult{}, err
	}
	now := s.now()
	inv, err := s.store.RotateInvite(ctx, who.FacilityID, id, hash, now.Add(InviteTTL), now)
	if err != nil {
		return InviteResult{}, err
	}
	if err := s.record(ctx, audit.Entry{FacilityID: who.FacilityID, ActorID: who.UserID, Action: "invite.resend", Resource: "invite", ResourceID: inv.ID}); err != nil {
		return InviteResult{}, err
	}
	return InviteResult{Invite: inv, Token: token, EmailSent: s.sendInvite(ctx, who.FacilityID, inv, token)}, nil
}

// sendInvite e-mails the invite link. The token and address are never logged.
func (s *Service) sendInvite(ctx context.Context, facilityID string, inv domain.Invite, token string) bool {
	if s.mail == nil {
		return false
	}
	name := "fasilitas kesehatan"
	if f, err := s.store.FacilityByID(ctx, facilityID); err == nil {
		name = f.Name
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	err := s.mail.Send(ctx, mailer.Message{
		To:      inv.Email,
		Subject: "Undangan bergabung di " + name,
		Body: fmt.Sprintf("Anda diundang bergabung di %s sebagai %s.\n\nBuka tautan ini untuk menerima undangan (berlaku 7 hari):\n%s/join?token=%s\n\nJika Anda tidak mengenal undangan ini, abaikan email ini.",
			name, inv.Role, s.webBaseURL, token),
	})
	if err != nil {
		slog.Warn("send invite e-mail failed", "invite_id", inv.ID, "error", err)
		return false
	}
	return true
}

// Invites lists pending invites. Admin only.
func (s *Service) Invites(ctx context.Context, who authctx.Principal) ([]domain.Invite, error) {
	if !s.isAdmin(who) {
		return nil, domain.ErrForbidden
	}
	return s.store.PendingInvites(ctx, who.FacilityID, s.now())
}

// RevokeInvite cancels a pending invite. Admin only.
func (s *Service) RevokeInvite(ctx context.Context, who authctx.Principal, id string) error {
	if !s.isAdmin(who) {
		return domain.ErrForbidden
	}
	if !uuidRe.MatchString(id) {
		return domain.ErrNotFound
	}
	if err := s.store.RevokeInvite(ctx, who.FacilityID, id, s.now()); err != nil {
		return err
	}
	return s.record(ctx, audit.Entry{FacilityID: who.FacilityID, ActorID: who.UserID, Action: "invite.revoke", Resource: "invite", ResourceID: id})
}

// InvitePreview is what an unauthenticated holder of an invite token may learn before signing in.
type InvitePreview struct {
	Valid        bool
	Role         string
	FacilityName string
	EmailHint    string // masked, e.g. d***@example.com
}

// PreviewInvite answers whether a token can still be accepted, so a client can check it before creating an account.
// An unknown, used, expired or revoked token all yield the same empty, not-valid answer (no error), so tokens cannot
// be probed; only the role, the facility name and a masked e-mail are ever returned. No account is needed, so it
// writes no audit row; the HTTP route is rate limited per client.
func (s *Service) PreviewInvite(ctx context.Context, token string) (InvitePreview, error) {
	if token == "" {
		return InvitePreview{}, nil
	}
	inv, err := s.store.PendingInviteByHash(ctx, hashToken(token), s.now())
	if errors.Is(err, domain.ErrNotFound) {
		return InvitePreview{}, nil
	}
	if err != nil {
		return InvitePreview{}, err
	}
	f, err := s.store.FacilityByID(ctx, inv.FacilityID)
	if errors.Is(err, domain.ErrNotFound) {
		return InvitePreview{}, nil
	}
	if err != nil {
		return InvitePreview{}, err
	}
	return InvitePreview{Valid: true, Role: inv.Role, FacilityName: f.Name, EmailHint: maskEmail(inv.Email)}, nil
}

// maskEmail keeps the first character of the local part: dokter@example.com becomes d***@example.com.
func maskEmail(e string) string {
	local, host, ok := strings.Cut(e, "@")
	if !ok || local == "" {
		return "***"
	}
	return string([]rune(local)[:1]) + "***@" + host
}

// AcceptInvite joins the caller to the invite's facility. The caller's account email must match the
// invite email. Any failure to match returns ErrInviteInvalid, so tokens cannot be probed. Credentials (required for a pharmacist, optional otherwise) are
// validated against the invited role before the invite is consumed, then saved (audited, IDs only).
func (s *Service) AcceptInvite(ctx context.Context, who authctx.Principal, token string, creds *domain.Credentials) (domain.Invite, error) {
	if who.UserID == "" {
		return domain.Invite{}, domain.ErrForbidden
	}
	if token == "" {
		return domain.Invite{}, domain.ErrInviteInvalid
	}
	inv, err := s.store.InviteByHash(ctx, hashToken(token))
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return domain.Invite{}, domain.ErrInviteInvalid
		}
		return domain.Invite{}, err
	}
	email, err := s.store.UserEmail(ctx, who.UserID)
	if err != nil {
		return domain.Invite{}, err
	}
	if !strings.EqualFold(email, inv.Email) {
		return domain.Invite{}, domain.ErrInviteInvalid
	}
	// A pharmacist hands out medicines under their own registration, so the STRA is not optional for them.
	if creds == nil && inv.Role == domain.RolePharmacist {
		creds = &domain.Credentials{}
	}
	if creds != nil {
		if err := validateCredentials(*creds, inv.Role); err != nil {
			return domain.Invite{}, err
		}
		// Saved before the invite is consumed: it is the caller's own data, and saving twice is harmless.
		if err := s.store.SaveCredentials(ctx, who.UserID, *creds); err != nil {
			return domain.Invite{}, err
		}
		if err := s.record(ctx, audit.Entry{FacilityID: inv.FacilityID, ActorID: who.UserID, Action: "practitioner.credentials.save", Resource: "user", ResourceID: who.UserID}); err != nil {
			return domain.Invite{}, err
		}
	}
	accepted, err := s.store.AcceptInvite(ctx, inv.ID, who.UserID, s.now())
	if err != nil {
		return domain.Invite{}, err
	}
	if err := s.record(ctx, audit.Entry{FacilityID: accepted.FacilityID, ActorID: who.UserID, Action: "invite.accept", Resource: "invite", ResourceID: accepted.ID}); err != nil {
		return domain.Invite{}, err
	}
	return accepted, nil
}

var (
	strRe  = regexp.MustCompile(`^[0-9]{16}$`)
	straRe = regexp.MustCompile(`^[0-9]{10,}$`)
)

// validateCredentials applies the web's rules: a doctor's STR is 16 digits, a pharmacist's STRA at least 10.
func validateCredentials(c domain.Credentials, role string) error {
	fields := map[string]string{}
	switch role {
	case domain.RoleDoctor:
		if !strRe.MatchString(c.STRNumber) {
			fields["credentials.str_number"] = "nomor STR harus 16 digit"
		}
	case domain.RolePharmacist:
		if !straRe.MatchString(c.STRANumber) {
			fields["credentials.stra_number"] = "nomor STRA minimal 10 digit"
		}
	}
	for name, v := range map[string]string{
		"credentials.str_expiry": c.STRExpiry, "credentials.sip_expiry": c.SIPExpiry, "credentials.sipa_expiry": c.SIPAExpiry,
	} {
		if v == "" {
			continue
		}
		if _, err := time.Parse("2006-01-02", v); err != nil {
			fields[name] = "format tanggal YYYY-MM-DD"
		}
	}
	for name, v := range map[string]string{"credentials.sip_number": c.SIPNumber, "credentials.sipa_number": c.SIPANumber} {
		if len(v) > 80 {
			fields[name] = "maksimal 80 karakter"
		}
	}
	if len(fields) > 0 {
		return &domain.ValidationError{Fields: fields}
	}
	return nil
}

func (s *Service) isAdmin(who authctx.Principal) bool {
	return who.HasFacility() && who.Role == domain.RoleAdmin
}

func (s *Service) record(ctx context.Context, e audit.Entry) error {
	if err := s.audit.Record(ctx, e); err != nil {
		return fmt.Errorf("audit %s: %w", e.Action, err)
	}
	return nil
}

var (
	postalRe      = regexp.MustCompile(`^[0-9]{5}$`)
	facilityCodeR = regexp.MustCompile(`^[0-9]{3,20}$`)
	uuidish       = uuidRe
)

// validateCreate checks a registration and builds the facility to store.
func validateCreate(in FacilityInput) (domain.Facility, error) {
	fields := map[string]string{}
	f := domain.Facility{Kind: in.Kind, ClinicClass: in.ClinicClass}
	switch in.Kind {
	case domain.KindSoloDoctor, domain.KindClinic, domain.KindHospital, domain.KindPharmacy:
	default:
		fields["kind"] = "pilih solo_doctor, clinic, hospital, atau pharmacy"
	}
	validateCommon(in, &f, fields)

	switch in.Kind {
	case domain.KindClinic:
		switch in.ClinicClass {
		case domain.ClassBersama, domain.ClassPratama, domain.ClassUtama:
		default:
			fields["clinic_class"] = "pilih bersama, pratama, atau utama"
		}
		if in.ClinicClass != domain.ClassBersama && strings.TrimSpace(in.OperatingPermitNumber) == "" {
			fields["operating_permit_number"] = "nomor izin praktik klinik wajib diisi"
		}
	default:
		if in.ClinicClass != "" {
			fields["clinic_class"] = "hanya untuk klinik"
		}
	}
	if len(in.Specialties) > 0 {
		if in.ClinicClass != domain.ClassUtama {
			fields["specialties"] = "hanya untuk klinik utama"
		} else if list, msg := cleanList(in.Specialties, 30); msg != "" {
			fields["specialties"] = msg
		} else {
			f.Specialties = list
		}
	}
	if in.Kind == domain.KindPharmacy {
		if f.SIANumber = strings.TrimSpace(in.SIANumber); f.SIANumber == "" || len(f.SIANumber) > 80 {
			fields["sia_number"] = "nomor SIA wajib diisi"
		}
		f.APJName = strings.TrimSpace(in.APJName)
		if utf8.RuneCountInString(f.APJName) > 120 {
			fields["apj_name"] = "maksimal 120 karakter"
		}
	} else if in.SIANumber != "" || in.APJName != "" {
		fields["sia_number"] = "hanya untuk apotek"
	}
	if in.Kind == domain.KindHospital {
		if in.FacilityCode != "" {
			if f.FacilityCode = strings.TrimSpace(in.FacilityCode); !facilityCodeR.MatchString(f.FacilityCode) {
				fields["facility_code"] = "kode fasilitas harus 3-20 digit"
			}
		}
		if in.HospitalClass != "" {
			switch in.HospitalClass {
			case "A", "B", "C", "D":
				f.HospitalClass = in.HospitalClass
			default:
				fields["hospital_class"] = "pilih A, B, C, atau D"
			}
		}
		if in.Beds < 0 || in.Beds > 10000 {
			fields["beds"] = "jumlah tempat tidur 0-10000"
		}
		f.Beds = in.Beds
		if list, msg := cleanList(in.Departments, 50); msg != "" {
			fields["departments"] = msg
		} else {
			f.Departments = list
		}
		f.AdminContactName = strings.TrimSpace(in.AdminContactName)
		if e := strings.TrimSpace(in.AdminContactEmail); e != "" {
			if a, err := mail.ParseAddress(e); err != nil || a.Address != e {
				fields["admin_contact.email"] = "format email tidak valid"
			} else {
				f.AdminContactEmail = e
			}
		}
		if utf8.RuneCountInString(f.AdminContactName) > 120 {
			fields["admin_contact.name"] = "maksimal 120 karakter"
		}
	} else if in.FacilityCode != "" || in.HospitalClass != "" || in.Beds != 0 || len(in.Departments) > 0 || in.AdminContactName != "" || in.AdminContactEmail != "" {
		fields["kind"] = "data rumah sakit hanya untuk rumah sakit"
	}

	if len(in.Documents) > 10 {
		fields["documents"] = "maksimal 10 dokumen"
	}
	for i, d := range in.Documents {
		switch d.Kind {
		case "operating_permit", "sia", "str", "sip", "stra", "sipa", "other":
		default:
			fields[fmt.Sprintf("documents[%d].kind", i)] = "jenis dokumen tidak dikenal"
		}
		if !uuidish.MatchString(d.FileID) {
			fields[fmt.Sprintf("documents[%d].file_id", i)] = "file_id tidak valid"
		}
	}
	if len(fields) > 0 {
		return domain.Facility{}, &domain.ValidationError{Fields: fields}
	}
	return f, nil
}

// validateUpdate checks the editable profile against the current facility (kind and class are immutable).
func validateUpdate(in FacilityInput, cur domain.Facility) (domain.Facility, error) {
	fields := map[string]string{}
	f := domain.Facility{Kind: cur.Kind, ClinicClass: cur.ClinicClass}
	if in.Kind != "" && in.Kind != cur.Kind {
		fields["kind"] = "jenis fasilitas tidak dapat diubah"
	}
	if in.ClinicClass != "" && in.ClinicClass != cur.ClinicClass {
		fields["clinic_class"] = "kelas klinik tidak dapat diubah; hubungi dukungan"
	}
	if len(fields) > 0 {
		return domain.Facility{}, &domain.ValidationError{Fields: fields, Code: "immutable_field"}
	}
	validateCommon(in, &f, fields)
	if cur.Kind == domain.KindClinic && cur.ClinicClass != domain.ClassBersama && strings.TrimSpace(in.OperatingPermitNumber) == "" {
		fields["operating_permit_number"] = "nomor izin praktik klinik wajib diisi"
	}
	// Specialties, hospital class and beds keep their stored value unless the request carries them; what it carries is
	// validated exactly as on create.
	f.Specialties, f.HospitalClass, f.Beds = cur.Specialties, cur.HospitalClass, cur.Beds
	if in.Specialties != nil {
		if list, msg := cleanList(in.Specialties, 30); msg != "" {
			fields["specialties"] = msg
		} else if len(list) > 0 && !(cur.Kind == domain.KindClinic && cur.ClinicClass == domain.ClassUtama) {
			fields["specialties"] = "hanya untuk klinik utama"
		} else {
			f.Specialties = list
		}
	}
	if in.HospitalClass != "" {
		switch {
		case cur.Kind != domain.KindHospital:
			fields["hospital_class"] = "data rumah sakit hanya untuk rumah sakit"
		case in.HospitalClass != "A" && in.HospitalClass != "B" && in.HospitalClass != "C" && in.HospitalClass != "D":
			fields["hospital_class"] = "pilih A, B, C, atau D"
		default:
			f.HospitalClass = in.HospitalClass
		}
	}
	if in.BedsSet {
		switch {
		case cur.Kind != domain.KindHospital && in.Beds != 0:
			fields["beds"] = "data rumah sakit hanya untuk rumah sakit"
		case in.Beds < 0 || in.Beds > 10000:
			fields["beds"] = "jumlah tempat tidur 0-10000"
		default:
			f.Beds = in.Beds
		}
	}
	f.Timezone = cur.Timezone
	if tz := strings.TrimSpace(in.Timezone); tz != "" {
		if _, err := time.LoadLocation(tz); err != nil || tz == "Local" {
			fields["timezone"] = "zona waktu tidak valid (nama IANA, mis. Asia/Jakarta)"
		}
		f.Timezone = tz
	}
	if in.LogoFileID != "" {
		if !uuidish.MatchString(in.LogoFileID) {
			fields["logo_file_id"] = "logo_file_id tidak valid"
		}
		f.LogoFileID = in.LogoFileID
	}
	if len(fields) > 0 {
		return domain.Facility{}, &domain.ValidationError{Fields: fields}
	}
	return f, nil
}

// validateCommon validates the profile fields shared by create and update and copies them into f.
func validateCommon(in FacilityInput, f *domain.Facility, fields map[string]string) {
	f.Name = strings.TrimSpace(in.Name)
	f.Address = strings.TrimSpace(in.Address)
	if n := utf8.RuneCountInString(f.Name); n < 3 || n > 120 {
		fields["name"] = "nama harus 3-120 karakter"
	}
	if phone := strings.TrimSpace(in.Phone); phone != "" {
		digits := nonDigits.ReplaceAllString(phone, "")
		if !phoneChars.MatchString(phone) || len(digits) < 6 || len(digits) > 15 {
			fields["phone"] = "nomor telepon tidak valid"
		} else {
			f.Phone = phone
		}
	}
	if e := strings.TrimSpace(in.Email); e != "" {
		if a, err := mail.ParseAddress(e); err != nil || a.Address != e || len(e) > 254 {
			fields["email"] = "format email tidak valid"
		} else {
			f.Email = strings.ToLower(e)
		}
	}
	if utf8.RuneCountInString(f.Address) > 300 {
		fields["address"] = "maksimal 300 karakter"
	}
	if f.City = strings.TrimSpace(in.City); utf8.RuneCountInString(f.City) > 100 {
		fields["city"] = "maksimal 100 karakter"
	}
	if pc := strings.TrimSpace(in.PostalCode); pc != "" {
		if !postalRe.MatchString(pc) {
			fields["postal_code"] = "kode pos harus 5 digit"
		}
		f.PostalCode = pc
	}
	if f.OperatingPermitNumber = strings.TrimSpace(in.OperatingPermitNumber); len(f.OperatingPermitNumber) > 80 {
		fields["operating_permit_number"] = "maksimal 80 karakter"
	}
	if f.PICName = strings.TrimSpace(in.PICName); utf8.RuneCountInString(f.PICName) > 120 {
		fields["person_in_charge.name"] = "maksimal 120 karakter"
	}
	if f.PICSIPNumber = strings.TrimSpace(in.PICSIPNumber); len(f.PICSIPNumber) > 80 {
		fields["person_in_charge.sip_number"] = "maksimal 80 karakter"
	}
	if list, msg := cleanList(in.Services, 30); msg != "" {
		fields["services"] = msg
	} else {
		f.Services = list
	}
}

// cleanList trims entries, drops blanks and repeats, and enforces the size limits.
func cleanList(in []string, maxItems int) ([]string, string) {
	if len(in) > maxItems {
		return nil, fmt.Sprintf("maksimal %d item", maxItems)
	}
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, v := range in {
		v = strings.TrimSpace(v)
		if v == "" || seen[strings.ToLower(v)] {
			continue
		}
		if utf8.RuneCountInString(v) > 80 {
			return nil, "setiap item maksimal 80 karakter"
		}
		seen[strings.ToLower(v)] = true
		out = append(out, v)
	}
	return out, ""
}

func newToken() (token, hash string, err error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", "", fmt.Errorf("generate invite token: %w", err)
	}
	token = base64.RawURLEncoding.EncodeToString(b)
	return token, hashToken(token), nil
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// MembersOf lists a facility's members for trusted in-process callers (cmd/api adapters, for example the permit overview of the
// compliance module, which applies its own role check). It does no authorization: never expose it through an endpoint.
func (s *Service) MembersOf(ctx context.Context, facilityID string) ([]domain.Member, error) {
	return s.store.Members(ctx, facilityID)
}
