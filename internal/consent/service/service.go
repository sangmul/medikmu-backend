// Package service implements the consent use cases (#51). Authorization is here: admin, doctor, nurse and staff work with
// consents. A consent is never edited or deleted; every read and write leaves an audit row with ids only.
package service

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/consent/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

var (
	staffRoles = map[string]bool{"admin": true, "doctor": true, "nurse": true, "staff": true}
	// Any staff role may read the templates and run the check (the consent strip is on every record screen).
	anyStaff = map[string]bool{"admin": true, "doctor": true, "nurse": true, "staff": true, "pharmacist": true, "finance": true}
	uuidRe   = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	dateRe   = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
)

// Service holds the use cases.
type Service struct {
	store    domain.Store
	patients domain.Patients
	audit    audit.Recorder
	now      func() time.Time
	zone     *time.Location
}

// Option customises a Service.
type Option func(*Service)

// WithClock replaces time.Now (tests).
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// New returns a Service. "Today" is the Asia/Jakarta day.
func New(store domain.Store, patients domain.Patients, rec audit.Recorder, opts ...Option) *Service {
	zone, err := time.LoadLocation("Asia/Jakarta")
	if err != nil {
		zone = time.FixedZone("WIB", 7*3600)
	}
	s := &Service{store: store, patients: patients, audit: rec, now: time.Now, zone: zone}
	for _, o := range opts {
		o(s)
	}
	return s
}

func (s *Service) today() string { return s.now().In(s.zone).Format("2006-01-02") }

func (s *Service) record(ctx context.Context, who authctx.Principal, action, resource, id string, meta map[string]any) error {
	if err := s.audit.Record(ctx, audit.Entry{FacilityID: who.FacilityID, ActorID: who.UserID, ActorRole: who.Role,
		Action: action, Resource: resource, ResourceID: id, Metadata: meta}); err != nil {
		return fmt.Errorf("audit %s: %w", action, err)
	}
	return nil
}

func allow(who authctx.Principal, roles map[string]bool) error {
	if !who.HasFacility() || !roles[who.Role] {
		return domain.ErrForbidden
	}
	return nil
}

func validDate(v string) bool {
	if !dateRe.MatchString(v) {
		return false
	}
	t, err := time.Parse("2006-01-02", v)
	return err == nil && t.Format("2006-01-02") == v
}

// Templates returns the wording of every type. Any staff role.
func (s *Service) Templates(_ context.Context, who authctx.Principal) ([]domain.Template, error) {
	if err := allow(who, anyStaff); err != nil {
		return nil, err
	}
	return domain.Templates, nil
}

// GiveInput is a POST /patients/{id}/consents.
type GiveInput struct {
	Type, Scope, Statement, GivenBy, Relation, Signature, Witness, Until string
}

// Give records a consent.
func (s *Service) Give(ctx context.Context, who authctx.Principal, patientID string, in GiveInput) (domain.Consent, error) {
	if err := allow(who, staffRoles); err != nil {
		return domain.Consent{}, err
	}
	if !uuidRe.MatchString(patientID) {
		return domain.Consent{}, domain.ErrPatientNotFound
	}
	patientName, err := s.patients.Name(ctx, who.FacilityID, who.Role, who.UserID, patientID)
	if err != nil {
		return domain.Consent{}, err
	}
	in.Scope, in.Statement, in.GivenBy = strings.TrimSpace(in.Scope), strings.TrimSpace(in.Statement), strings.TrimSpace(in.GivenBy)
	in.Signature, in.Witness = strings.TrimSpace(in.Signature), strings.TrimSpace(in.Witness)
	bad := map[string]string{}
	tpl, ok := domain.TemplateFor(in.Type)
	if !ok {
		bad["type"] = "unknown consent type"
	}
	relOK := false
	for _, r := range domain.Relations {
		relOK = relOK || r == in.Relation
	}
	if !relOK {
		bad["relation"] = "must be Patient, Parent, Guardian, Spouse or Other"
	}
	if in.GivenBy == "" {
		bad["given_by"] = "required"
	} else if utf8.RuneCountInString(in.GivenBy) > 120 {
		bad["given_by"] = "at most 120 characters"
	} else if relOK && in.Relation != "Patient" && strings.EqualFold(in.GivenBy, strings.TrimSpace(patientName)) {
		bad["given_by"] = "must differ from the patient's name when someone else gives the consent"
	}
	if utf8.RuneCountInString(in.Signature) < 3 {
		bad["signature"] = "type the full name (at least 3 characters)"
	} else if utf8.RuneCountInString(in.Signature) > 120 {
		bad["signature"] = "at most 120 characters"
	}
	if in.Witness == "" {
		bad["witness"] = "required"
	} else if utf8.RuneCountInString(in.Witness) > 120 {
		bad["witness"] = "at most 120 characters"
	}
	if in.Type == domain.TypeProcedure && in.Scope == "" {
		bad["scope"] = "required for a procedure"
	}
	if utf8.RuneCountInString(in.Scope) > 300 {
		bad["scope"] = "at most 300 characters"
	}
	statement := tpl.Text
	if in.Statement != "" {
		switch {
		case in.Type != domain.TypeProcedure:
			bad["statement"] = "a custom statement is only accepted for a procedure"
		case utf8.RuneCountInString(in.Statement) > 2000:
			bad["statement"] = "at most 2000 characters"
		default:
			statement = in.Statement
		}
	}
	today := s.today()
	if in.Until != "" {
		if !validDate(in.Until) {
			bad["until"] = "must be a real date (YYYY-MM-DD)"
		} else if in.Until < today {
			bad["until"] = "must not be before today"
		}
	}
	if len(bad) > 0 {
		return domain.Consent{}, &domain.ValidationError{Fields: bad}
	}
	c, err := s.store.Insert(ctx, domain.Consent{FacilityID: who.FacilityID, PatientID: patientID, Type: in.Type, Scope: in.Scope, GivenBy: in.GivenBy,
		Relation: in.Relation, Statement: statement, Signature: in.Signature, Witness: in.Witness, Date: today, Until: in.Until, At: s.now().UTC(),
		RecordedBy: domain.Person{ID: who.UserID}})
	if err != nil {
		return domain.Consent{}, err
	}
	if err := s.record(ctx, who, "consent.create", "patient", patientID, map[string]any{"consent_id": c.ID, "type": c.Type}); err != nil {
		return domain.Consent{}, err
	}
	return c, nil
}

// ListInput filters the lists.
type ListInput struct {
	PatientID, Type, Status, From, To, Query, Cursor string
	Active                                           *bool
	Limit                                            int
}

// PatientList is GET /patients/{id}/consents.
type PatientList struct {
	Page         domain.Page
	ActiveByType map[string]string // type -> consent id, "" when none
	Today        string
}

func (s *Service) validateFilter(in ListInput) (domain.Filter, error) {
	bad := map[string]string{}
	if in.Type != "" {
		if _, ok := domain.TemplateFor(in.Type); !ok {
			bad["type"] = "unknown consent type"
		}
	}
	switch in.Status {
	case "", domain.StatusActive, domain.StatusWithdrawn, domain.StatusExpired:
	default:
		bad["status"] = "must be active, withdrawn or expired"
	}
	for k, v := range map[string]string{"from": in.From, "to": in.To} {
		if v != "" && !validDate(v) {
			bad[k] = "must be a date (YYYY-MM-DD)"
		}
	}
	if in.PatientID != "" && !uuidRe.MatchString(in.PatientID) {
		bad["patient_id"] = "must be an id"
	}
	if utf8.RuneCountInString(in.Query) > 80 {
		bad["q"] = "at most 80 characters"
	}
	if len(bad) > 0 {
		return domain.Filter{}, &domain.ValidationError{Fields: bad}
	}
	return domain.Filter{PatientID: in.PatientID, Type: in.Type, Status: in.Status, From: in.From, To: in.To, Query: strings.TrimSpace(in.Query),
		Today: s.today(), Limit: in.Limit, Cursor: in.Cursor}, nil
}

func (s *Service) list(ctx context.Context, who authctx.Principal, f domain.Filter) (domain.Page, error) {
	page, err := s.store.List(ctx, who.FacilityID, f)
	if errors.Is(err, domain.ErrBadCursor) {
		return domain.Page{}, &domain.ValidationError{Fields: map[string]string{"cursor": "invalid"}}
	}
	return page, err
}

// ForPatient lists a patient's consents. Audited as consent.read.
func (s *Service) ForPatient(ctx context.Context, who authctx.Principal, patientID string, in ListInput) (PatientList, error) {
	if err := allow(who, staffRoles); err != nil {
		return PatientList{}, err
	}
	if !uuidRe.MatchString(patientID) {
		return PatientList{}, domain.ErrPatientNotFound
	}
	if _, err := s.patients.Name(ctx, who.FacilityID, who.Role, who.UserID, patientID); err != nil {
		return PatientList{}, err
	}
	in.PatientID = patientID
	f, err := s.validateFilter(in)
	if err != nil {
		return PatientList{}, err
	}
	if in.Active != nil {
		f.Status = domain.StatusInactive
		if *in.Active {
			f.Status = domain.StatusActive
		}
	}
	page, err := s.list(ctx, who, f)
	if err != nil {
		return PatientList{}, err
	}
	active, err := s.store.ActiveByType(ctx, who.FacilityID, patientID, f.Today)
	if err != nil {
		return PatientList{}, err
	}
	out := PatientList{Page: page, ActiveByType: map[string]string{}, Today: f.Today}
	for _, t := range domain.Templates {
		out.ActiveByType[t.Type] = active[t.Type].ID
	}
	if err := s.record(ctx, who, "consent.read", "patient", patientID, map[string]any{"type": in.Type, "count": len(page.Consents)}); err != nil {
		return PatientList{}, err
	}
	return out, nil
}

// Register lists the clinic's consents. Audited once per call with the filter (never the patient-name query).
func (s *Service) Register(ctx context.Context, who authctx.Principal, in ListInput) (domain.Page, string, error) {
	if err := allow(who, staffRoles); err != nil {
		return domain.Page{}, "", err
	}
	f, err := s.validateFilter(in)
	if err != nil {
		return domain.Page{}, "", err
	}
	page, err := s.list(ctx, who, f)
	if err != nil {
		return domain.Page{}, "", err
	}
	if err := s.record(ctx, who, "consent.read", "consent_register", who.FacilityID,
		map[string]any{"type": f.Type, "status": f.Status, "patient_id": f.PatientID, "from": f.From, "to": f.To, "has_query": f.Query != "", "count": len(page.Consents)}); err != nil {
		return domain.Page{}, "", err
	}
	return page, f.Today, nil
}

// Withdraw adds the withdrawal to a consent.
func (s *Service) Withdraw(ctx context.Context, who authctx.Principal, id, reason string) (domain.Consent, error) {
	if err := allow(who, staffRoles); err != nil {
		return domain.Consent{}, err
	}
	if !uuidRe.MatchString(id) {
		return domain.Consent{}, domain.ErrNotFound
	}
	reason = strings.TrimSpace(reason)
	if n := utf8.RuneCountInString(reason); n < 3 || n > 300 {
		return domain.Consent{}, &domain.ValidationError{Fields: map[string]string{"reason": "3 to 300 characters"}}
	}
	c, err := s.store.Withdraw(ctx, who.FacilityID, id, who.UserID, reason, s.now().UTC())
	if err != nil {
		return domain.Consent{}, err
	}
	if err := s.record(ctx, who, "consent.withdraw", "patient", c.PatientID, map[string]any{"consent_id": c.ID, "type": c.Type}); err != nil {
		return domain.Consent{}, err
	}
	return c, nil
}

// Check is the answer of GET /patients/{id}/consents/check.
type Check struct {
	Type, ConsentID, Until string
	Active                 bool
}

// Check reports whether the patient has an active consent of a type. Any staff role. Audited as consent.check.
func (s *Service) Check(ctx context.Context, who authctx.Principal, patientID, typ string) (Check, error) {
	if err := allow(who, anyStaff); err != nil {
		return Check{}, err
	}
	if _, ok := domain.TemplateFor(typ); !ok {
		return Check{}, &domain.ValidationError{Fields: map[string]string{"type": "unknown consent type"}}
	}
	if !uuidRe.MatchString(patientID) {
		return Check{}, domain.ErrPatientNotFound
	}
	if _, err := s.patients.Name(ctx, who.FacilityID, who.Role, who.UserID, patientID); err != nil {
		return Check{}, err
	}
	res, err := s.has(ctx, who.FacilityID, patientID, typ)
	if err != nil {
		return Check{}, err
	}
	if err := s.record(ctx, who, "consent.check", "patient", patientID, map[string]any{"type": typ, "active": res.Active}); err != nil {
		return Check{}, err
	}
	return res, nil
}

func (s *Service) has(ctx context.Context, facilityID, patientID, typ string) (Check, error) {
	active, err := s.store.ActiveByType(ctx, facilityID, patientID, s.today())
	if err != nil {
		return Check{}, err
	}
	c, ok := active[typ]
	if !ok {
		return Check{Type: typ}, nil
	}
	return Check{Type: typ, Active: true, ConsentID: c.ID, Until: c.Until}, nil
}

// HasActive is the port other modules call (for example immunization before a dose): is there an active consent of the type for
// the patient of this facility? It is a trusted in-process call: the calling module authorizes its own request, and nothing
// about the consent beyond yes or no leaves this function.
func (s *Service) HasActive(ctx context.Context, facilityID, patientID, typ string) (bool, error) {
	if _, ok := domain.TemplateFor(typ); !ok {
		return false, fmt.Errorf("unknown consent type %q", typ)
	}
	if !uuidRe.MatchString(patientID) || !uuidRe.MatchString(facilityID) {
		return false, nil
	}
	res, err := s.has(ctx, facilityID, patientID, typ)
	return res.Active, err
}

// Today is the Asia/Jakarta day the active flags are computed on.
func (s *Service) Today() string { return s.today() }
