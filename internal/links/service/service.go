// Package service implements the links use cases (#28). Authorization lives here: the patient app's endpoints need an
// account without an active facility and a family member it owns; the staff endpoints need a facility role.
package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/links/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

var (
	uuidRe   = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	dateRe   = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	digits4  = regexp.MustCompile(`^\d{4}$`)
	nonDigit = regexp.MustCompile(`\D`)
)

// codeAlphabet leaves out characters that read alike (I, L, O, 0, 1).
const codeAlphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"

// Service holds the links use cases.
type Service struct {
	store    domain.Store
	audit    audit.Recorder
	patients domain.Patients     // nil: link-at-check-in answers ErrForbidden
	appts    domain.Appointments // nil: same
	now      func() time.Time
}

// Option customises a Service.
type Option func(*Service)

// WithPatients connects the patients module (check-in picks or creates a record).
func WithPatients(p domain.Patients) Option { return func(s *Service) { s.patients = p } }

// WithAppointments connects the appointments module (link-at-check-in reads the booking and sets its patient).
func WithAppointments(a domain.Appointments) Option { return func(s *Service) { s.appts = a } }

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

var _ domain.Resolver = (*Service)(nil)

func patientCaller(who authctx.Principal) bool { return who.UserID != "" && !who.HasFacility() }

func staffRole(role string) bool {
	switch role {
	case "admin", "doctor", "nurse", "staff":
		return true
	}
	return false
}

func staffCaller(who authctx.Principal) bool { return who.HasFacility() && staffRole(who.Role) }

// PatientsFor is the access rule: the active links of a family member the user owns. It is the port the records, labs,
// prescriptions, KIA and medication endpoints call; another account's member is ErrFamilyMemberNotFound (their 404).
func (s *Service) PatientsFor(ctx context.Context, userID, familyMemberID string) ([]domain.PatientRef, error) {
	if userID == "" || !uuidRe.MatchString(familyMemberID) {
		return nil, domain.ErrFamilyMemberNotFound
	}
	return s.store.ActivePatients(ctx, userID, familyMemberID)
}

// Linked reports whether a record has an active link (never says to whom). Port of the patients module.
func (s *Service) Linked(ctx context.Context, facilityID, patientID string) (bool, error) {
	return s.store.Linked(ctx, facilityID, patientID)
}

// AccountOf returns the account and family member a record of the facility is linked to, and false when it has no active link.
// Port of the chat module for staff-initiated chats: the caller (the chat service) has authorized the staff member and never
// returns the ids to them.
func (s *Service) AccountOf(ctx context.Context, facilityID, patientID string) (userID, memberID string, found bool, err error) {
	if !uuidRe.MatchString(facilityID) || !uuidRe.MatchString(patientID) {
		return "", "", false, nil
	}
	return s.store.AccountOf(ctx, facilityID, patientID)
}

// ClaimInput is POST /family-members/{id}/patient-links.
type ClaimInput struct {
	FacilityID string
	MRN        string
	BirthDate  string
	Method     string
	Value      string
}

// Claim links a family member to an existing facility record after verifying the caller knows it. Every mismatch (no
// such facility, record, birth date or a wrong verification) is the same ErrLinkNotFound. Errors:
// *ValidationError, ErrFamilyMemberNotFound, ErrLinkNotFound, ErrPatientAlreadyLinked, ErrLinkExists, *RateLimitedError.
func (s *Service) Claim(ctx context.Context, who authctx.Principal, memberID string, in ClaimInput) (domain.View, error) {
	if !patientCaller(who) {
		return domain.View{}, domain.ErrForbidden
	}
	if !uuidRe.MatchString(memberID) {
		return domain.View{}, domain.ErrFamilyMemberNotFound
	}
	if ok, err := s.store.OwnsMember(ctx, who.UserID, memberID); err != nil {
		return domain.View{}, err
	} else if !ok {
		return domain.View{}, domain.ErrFamilyMemberNotFound
	}
	in.MRN = strings.TrimSpace(in.MRN)
	in.Value = strings.TrimSpace(in.Value)
	fields := map[string]string{}
	if !uuidRe.MatchString(in.FacilityID) {
		fields["facility_id"] = "must be a valid id"
	}
	if in.MRN == "" || len(in.MRN) > 30 {
		fields["mrn"] = "required, at most 30 characters"
	}
	if _, err := time.Parse(time.DateOnly, in.BirthDate); err != nil || !dateRe.MatchString(in.BirthDate) {
		fields["birth_date"] = "must be a date (YYYY-MM-DD)"
	}
	var codeHash []byte
	switch in.Method {
	case domain.MethodPhoneLast4, domain.MethodNIKLast4:
		if !digits4.MatchString(in.Value) {
			fields["verification.value"] = "must be 4 digits"
		}
	case domain.MethodClinicCode:
		code := normalizeCode(in.Value)
		if len(code) != 8 {
			fields["verification.value"] = "must be the 8-character code from the clinic"
		} else {
			h := sha256.Sum256([]byte(code))
			codeHash = h[:]
		}
	default:
		fields["verification.method"] = "must be phone_last4, nik_last4 or clinic_code"
	}
	if len(fields) > 0 {
		return domain.View{}, &domain.ValidationError{Fields: fields}
	}

	now := s.now()
	attempt, err := s.store.BeginAttempt(ctx, who.UserID, now)
	if err != nil {
		return domain.View{}, err
	}
	cand, err := s.store.FindCandidate(ctx, strings.ToLower(in.FacilityID), in.MRN, in.BirthDate)
	found := err == nil
	if err != nil && !errors.Is(err, domain.ErrLinkNotFound) {
		return domain.View{}, err
	}
	// The comparison runs for a missing record too (against a value that cannot match), so a miss does no less work.
	expected := "-"
	switch in.Method {
	case domain.MethodPhoneLast4:
		expected = last4(cand.Phone)
	case domain.MethodNIKLast4:
		expected = last4(cand.NIK)
	case domain.MethodClinicCode:
		expected = "code"
	}
	given := in.Value
	if in.Method == domain.MethodClinicCode {
		given = "code" // verified by consuming the code inside CreateLink
	}
	same := subtle.ConstantTimeCompare([]byte(given), []byte(expected)) == 1
	if !found || !same || expected == "" || expected == "-" {
		slog.Warn("patient link claim failed", "user_id", who.UserID, "attempt_id", attempt)
		return domain.View{}, domain.ErrLinkNotFound
	}
	v, err := s.store.CreateLink(ctx, domain.NewLink{FamilyMemberID: memberID, PatientID: cand.PatientID, UserID: who.UserID,
		CreatedVia: domain.ViaClaim, ConsentAt: now, CodeHash: codeHash})
	if errors.Is(err, domain.ErrLinkNotFound) { // a wrong or expired clinic code
		slog.Warn("patient link claim failed", "user_id", who.UserID, "attempt_id", attempt)
		return domain.View{}, err
	}
	if err := s.store.MarkVerified(ctx, attempt); err != nil {
		return domain.View{}, err
	}
	if err != nil {
		return domain.View{}, err
	}
	if err := s.record(ctx, who, "patient_link.create", v, map[string]any{"created_via": domain.ViaClaim, "method": in.Method}); err != nil {
		return domain.View{}, err
	}
	return v, nil
}

func last4(s string) string {
	d := nonDigit.ReplaceAllString(s, "")
	if len(d) < 4 {
		return ""
	}
	return d[len(d)-4:]
}

func normalizeCode(c string) string {
	return strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(strings.TrimSpace(c)))
}

// List returns the active links of a member the caller owns.
func (s *Service) List(ctx context.Context, who authctx.Principal, memberID string) ([]domain.View, error) {
	if !patientCaller(who) {
		return nil, domain.ErrForbidden
	}
	if !uuidRe.MatchString(memberID) {
		return nil, domain.ErrFamilyMemberNotFound
	}
	return s.store.Links(ctx, who.UserID, memberID)
}

// Unlink ends a link the caller owns. The clinic's record is untouched; the member's data from that facility disappears
// from the app at once because every read goes through PatientsFor.
func (s *Service) Unlink(ctx context.Context, who authctx.Principal, memberID, linkID string) error {
	if !patientCaller(who) {
		return domain.ErrForbidden
	}
	if !uuidRe.MatchString(memberID) {
		return domain.ErrFamilyMemberNotFound
	}
	if !uuidRe.MatchString(linkID) {
		return domain.ErrLinkNotFound
	}
	if ok, err := s.store.OwnsMember(ctx, who.UserID, memberID); err != nil {
		return err
	} else if !ok {
		return domain.ErrFamilyMemberNotFound
	}
	v, err := s.store.Revoke(ctx, who.UserID, memberID, linkID, s.now())
	if err != nil {
		return err
	}
	return s.record(ctx, who, "patient_link.revoke", v, map[string]any{"by": "owner"})
}

// UnlinkPatient is the clinic's way to end the link of one of its records (a mistaken link). Staff only; audited.
func (s *Service) UnlinkPatient(ctx context.Context, who authctx.Principal, patientID string) error {
	if !staffCaller(who) {
		return domain.ErrForbidden
	}
	if !uuidRe.MatchString(patientID) {
		return domain.ErrLinkNotFound
	}
	v, err := s.store.RevokeByPatient(ctx, who.FacilityID, patientID, who.UserID, s.now())
	if err != nil {
		return err
	}
	return s.record(ctx, who, "patient_link.revoke", v, map[string]any{"by": "clinic"})
}

// Code is a freshly generated clinic code. It is shown once; only its hash is stored.
type Code struct {
	Code      string // XXXX-XXXX
	ExpiresAt time.Time
}

// CreateCode issues a one-time code (valid 7 days) for a record of the caller's facility; older unused codes of the
// record stop working. Errors: ErrForbidden, ErrPatientNotFound.
func (s *Service) CreateCode(ctx context.Context, who authctx.Principal, patientID string) (Code, error) {
	if !staffCaller(who) {
		return Code{}, domain.ErrForbidden
	}
	if !uuidRe.MatchString(patientID) {
		return Code{}, domain.ErrPatientNotFound
	}
	raw, err := newCode()
	if err != nil {
		return Code{}, err
	}
	h := sha256.Sum256([]byte(raw))
	now := s.now()
	exp := now.Add(domain.CodeLifetime)
	if err := s.store.CreateCode(ctx, who.FacilityID, patientID, h[:], exp, who.UserID, now); err != nil {
		return Code{}, err
	}
	if err := s.audit.Record(ctx, audit.Entry{FacilityID: who.FacilityID, ActorID: who.UserID, ActorRole: who.Role, Action: "patient_link.code_create",
		Resource: "patient", ResourceID: patientID, Metadata: map[string]any{"expires_at": exp.UTC().Format(time.RFC3339)}}); err != nil {
		return Code{}, fmt.Errorf("audit: %w", err)
	}
	return Code{Code: raw[:4] + "-" + raw[4:], ExpiresAt: exp}, nil
}

func newCode() (string, error) {
	out := make([]byte, 0, 8)
	buf := make([]byte, 16)
	for len(out) < 8 {
		if _, err := rand.Read(buf); err != nil {
			return "", fmt.Errorf("random code: %w", err)
		}
		for _, b := range buf {
			if int(b) < 256-256%len(codeAlphabet) && len(out) < 8 { // no modulo bias
				out = append(out, codeAlphabet[int(b)%len(codeAlphabet)])
			}
		}
	}
	return string(out), nil
}

// LinkAppointmentInput is POST /appointments/{id}/link-patient: an existing patient or a new record, never both.
type LinkAppointmentInput struct {
	PatientID string
	Create    *domain.PatientInput
	Consent   bool
}

// LinkResult is the outcome of the link at check-in.
type LinkResult struct {
	AppointmentID string
	PatientID     string
	LinkID        string
}

// LinkAppointment links the family member of an app booking to a record of the caller's facility: it picks an existing
// patient or creates one from the front desk's input, with the consent captured at the desk. Errors: ErrForbidden,
// ErrAppointmentNotFound, ErrNoFamilyMember, ErrPatientNotFound, ErrConsentRequired, ErrPatientAlreadyLinked,
// ErrLinkExists, ErrOtherPatient, *ValidationError.
func (s *Service) LinkAppointment(ctx context.Context, who authctx.Principal, appointmentID string, in LinkAppointmentInput) (LinkResult, error) {
	if !staffCaller(who) || s.patients == nil || s.appts == nil {
		return LinkResult{}, domain.ErrForbidden
	}
	if !uuidRe.MatchString(appointmentID) {
		return LinkResult{}, domain.ErrAppointmentNotFound
	}
	if (in.PatientID == "") == (in.Create == nil) {
		return LinkResult{}, &domain.ValidationError{Fields: map[string]string{"patient_id": "send either patient_id or create"}}
	}
	if in.PatientID != "" && !uuidRe.MatchString(in.PatientID) {
		return LinkResult{}, &domain.ValidationError{Fields: map[string]string{"patient_id": "must be a valid id"}}
	}
	if !in.Consent {
		return LinkResult{}, domain.ErrConsentRequired
	}
	facts, err := s.appts.Facts(ctx, who.FacilityID, appointmentID)
	if err != nil {
		return LinkResult{}, err
	}
	if facts.FamilyMemberID == "" || facts.BookedByUserID == "" {
		return LinkResult{}, domain.ErrNoFamilyMember
	}
	patientID := in.PatientID
	if in.Create != nil {
		id, err := s.patients.Create(ctx, domain.PrincipalRef{UserID: who.UserID, FacilityID: who.FacilityID, Role: who.Role}, *in.Create, in.Consent)
		if err != nil {
			return LinkResult{}, err
		}
		patientID = id
	} else if ok, err := s.patients.Exists(ctx, who.FacilityID, patientID); err != nil {
		return LinkResult{}, err
	} else if !ok {
		return LinkResult{}, domain.ErrPatientNotFound
	}
	if facts.PatientID != "" && !strings.EqualFold(facts.PatientID, patientID) {
		return LinkResult{}, domain.ErrOtherPatient
	}
	v, err := s.store.CreateLink(ctx, domain.NewLink{FamilyMemberID: facts.FamilyMemberID, PatientID: patientID, UserID: facts.BookedByUserID,
		CreatedVia: domain.ViaCheckIn, ConsentAt: s.now()})
	if err != nil {
		return LinkResult{}, err
	}
	if err := s.appts.SetPatient(ctx, who.FacilityID, appointmentID, patientID); err != nil {
		// Keep the two in step: undo the link rather than leave a link the visit does not show.
		if _, rerr := s.store.RevokeByPatient(ctx, who.FacilityID, patientID, who.UserID, s.now()); rerr != nil {
			slog.Error("undo patient link failed", "link_id", v.ID, "error", rerr)
		}
		return LinkResult{}, err
	}
	if err := s.record(ctx, who, "patient_link.create", v, map[string]any{"created_via": domain.ViaCheckIn, "appointment_id": appointmentID}); err != nil {
		return LinkResult{}, err
	}
	return LinkResult{AppointmentID: appointmentID, PatientID: patientID, LinkID: v.ID}, nil
}

// record writes the audit row of a link change: ids and enums only.
func (s *Service) record(ctx context.Context, who authctx.Principal, action string, v domain.View, meta map[string]any) error {
	meta["link_id"] = v.ID
	meta["family_member_id"] = v.FamilyMemberID
	role := who.Role
	if role == "" {
		role = "patient"
	}
	err := s.audit.Record(ctx, audit.Entry{FacilityID: v.FacilityID, ActorID: who.UserID, ActorRole: role, Action: action,
		Resource: "patient", ResourceID: v.PatientID, Metadata: meta})
	if err != nil {
		return fmt.Errorf("audit: %w", err)
	}
	return nil
}
