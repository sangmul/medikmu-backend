// Package service implements the immunization use cases (#33). Staff record, void and annotate doses of their facility's
// patients; the patient app reads the same rules over every linked record of a family member the caller owns.
package service

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/immunization/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

var (
	uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	wib    = time.FixedZone("WIB", 7*3600)
)

// Service holds the use cases.
type Service struct {
	store    domain.Store
	patients domain.Patients
	members  domain.Members
	audit    audit.Recorder
	now      func() time.Time
}

// Option customises a Service.
type Option func(*Service)

// WithClock replaces time.Now (tests).
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// WithMembers connects the patient app's access rule (#28). Without it the /kia endpoints answer ErrForbidden.
func WithMembers(m domain.Members) Option { return func(s *Service) { s.members = m } }

// New builds a Service.
func New(store domain.Store, patients domain.Patients, rec audit.Recorder, opts ...Option) *Service {
	s := &Service{store: store, patients: patients, audit: rec, now: time.Now}
	for _, o := range opts {
		o(s)
	}
	return s
}

func (s *Service) today() string { return s.now().In(wib).Format(time.DateOnly) }

func (s *Service) record(ctx context.Context, facilityID, actorID, role, action, resourceID, patientID string, meta map[string]any) error {
	err := s.audit.Record(ctx, audit.Entry{FacilityID: facilityID, ActorID: actorID, ActorRole: role, Action: action, Resource: "immunization", ResourceID: resourceID, PatientID: patientID, Metadata: meta})
	if err != nil {
		return fmt.Errorf("audit %s: %w", action, err)
	}
	return nil
}

func (s *Service) subject(ctx context.Context, actor authctx.Principal, patientID string) (domain.Subject, error) {
	if !actor.HasFacility() || !domain.CanRecord(actor.Role) {
		return domain.Subject{}, domain.ErrForbidden
	}
	if !uuidRe.MatchString(patientID) {
		return domain.Subject{}, domain.ErrPatientNotFound
	}
	return s.patients.Subject(ctx, actor.FacilityID, patientID)
}

// Input is POST /patients/{id}/immunizations.
type Input struct {
	Code, Custom, Date, BatchNo, Expiry, Site, Vaccinator, ConsentID, LotID string
}

func validDate(v string) bool {
	_, err := time.Parse(time.DateOnly, v)
	return err == nil
}

func text(f map[string]string, name, v string, max int) string {
	v = strings.TrimSpace(v)
	switch n := utf8.RuneCountInString(v); {
	case n == 0:
		f[name] = "required"
	case n > max:
		f[name] = fmt.Sprintf("must be at most %d characters", max)
	}
	return v
}

// Record records a dose (admin, doctor, nurse). Errors: ErrPatientNotFound, ErrDoseAlreadyGiven, *domain.BlockedError,
// ErrVialExpired, ErrDateBeforeBirth, ErrConsentRequired, *domain.ValidationError.
func (s *Service) Record(ctx context.Context, actor authctx.Principal, patientID string, in Input) (domain.Record, error) {
	sub, err := s.subject(ctx, actor, patientID)
	if err != nil {
		return domain.Record{}, err
	}
	f := map[string]string{}
	code := strings.TrimSpace(in.Code)
	known := false
	for _, d := range domain.Schedule() {
		known = known || d.Code == code
	}
	custom := ""
	switch {
	case code == domain.CodeCustom:
		custom = text(f, "custom", in.Custom, domain.MaxCustomRunes)
	case !known:
		f["code"] = "must be a schedule code or custom"
	}
	if !validDate(in.Date) {
		f["date"] = "format YYYY-MM-DD"
	} else if in.Date > s.today() {
		f["date"] = "cannot be in the future"
	}
	batch := text(f, "batch_no", in.BatchNo, domain.MaxBatchRunes)
	if !validDate(in.Expiry) {
		f["expiry"] = "format YYYY-MM-DD"
	}
	if !slices.Contains(domain.Sites, in.Site) {
		f["site"] = "must be one of: " + strings.Join(domain.Sites, ", ")
	}
	vaccinator := text(f, "vaccinator", in.Vaccinator, domain.MaxVaccinatorRunes)
	for name, v := range map[string]string{"consent_id": in.ConsentID, "lot_id": in.LotID} {
		if v != "" && !uuidRe.MatchString(v) {
			f[name] = "must be a valid id"
		}
	}
	if len(f) > 0 {
		return domain.Record{}, &domain.ValidationError{Fields: f}
	}
	if in.Expiry < in.Date {
		return domain.Record{}, domain.ErrVialExpired
	}
	if in.Date < sub.BirthDate {
		return domain.Record{}, domain.ErrDateBeforeBirth
	}
	if in.ConsentID == "" {
		return domain.Record{}, domain.ErrConsentRequired
	}
	if code != domain.CodeCustom {
		existing, err := s.store.List(ctx, actor.FacilityID, sub.ID, false)
		if err != nil {
			return domain.Record{}, err
		}
		for _, st := range domain.ScheduleFor(sub.BirthDate, existing, in.Date) {
			if st.Code != code {
				continue
			}
			switch st.State {
			case domain.StateGiven:
				return domain.Record{}, domain.ErrDoseAlreadyGiven
			case domain.StateBlocked:
				return domain.Record{}, &domain.BlockedError{Reason: st.Reason}
			}
		}
	}
	saved, err := s.store.Create(ctx, domain.Record{FacilityID: actor.FacilityID, PatientID: sub.ID, Code: code, Custom: custom, Date: in.Date, BatchNo: batch, Expiry: in.Expiry,
		Site: in.Site, Vaccinator: vaccinator, ConsentID: in.ConsentID, LotID: in.LotID, CreatedBy: actor.UserID})
	if err != nil {
		return domain.Record{}, err
	}
	if err := s.record(ctx, actor.FacilityID, actor.UserID, actor.Role, "immunization.create", saved.ID, sub.ID, map[string]any{"code": code}); err != nil {
		return domain.Record{}, err
	}
	return saved, nil
}

// Overview is a child's schedule with the doses given outside it.
type Overview struct {
	Subject   domain.Subject
	AgeMonths int
	Doses     []domain.Status
	Custom    []domain.Record
	Voided    []domain.Record
}

func overview(birth, today string, recs []domain.Record) Overview {
	o := Overview{AgeMonths: domain.AgeMonths(birth, today), Doses: domain.ScheduleFor(birth, recs, today), Custom: []domain.Record{}, Voided: []domain.Record{}}
	for _, r := range recs {
		switch {
		case r.Void != nil:
			o.Voided = append(o.Voided, r)
		case r.Code == domain.CodeCustom:
			o.Custom = append(o.Custom, r)
		}
	}
	return o
}

// List returns a child's schedule and records (admin, doctor, nurse). Audited.
func (s *Service) List(ctx context.Context, actor authctx.Principal, patientID string, includeVoided bool) (Overview, error) {
	sub, err := s.subject(ctx, actor, patientID)
	if err != nil {
		return Overview{}, err
	}
	recs, err := s.store.List(ctx, actor.FacilityID, sub.ID, includeVoided)
	if err != nil {
		return Overview{}, err
	}
	if err := s.record(ctx, actor.FacilityID, actor.UserID, actor.Role, "immunization.read", "", sub.ID, nil); err != nil {
		return Overview{}, err
	}
	o := overview(sub.BirthDate, s.today(), recs)
	o.Subject = sub
	return o, nil
}

// Void marks a dose as entered by mistake. The row is kept.
func (s *Service) Void(ctx context.Context, actor authctx.Principal, id, reason string) (domain.Record, error) {
	if !actor.HasFacility() || !domain.CanRecord(actor.Role) {
		return domain.Record{}, domain.ErrForbidden
	}
	if !uuidRe.MatchString(id) {
		return domain.Record{}, domain.ErrDoseNotFound
	}
	f := map[string]string{}
	reason = strings.TrimSpace(reason)
	if n := utf8.RuneCountInString(reason); n < domain.MinTextRunes || n > domain.MaxNoteRunes {
		f["reason"] = fmt.Sprintf("must be %d to %d characters", domain.MinTextRunes, domain.MaxNoteRunes)
		return domain.Record{}, &domain.ValidationError{Fields: f}
	}
	r, err := s.store.Void(ctx, actor.FacilityID, id, actor.UserID, reason, s.now().UTC())
	if err != nil {
		return domain.Record{}, err
	}
	if err := s.record(ctx, actor.FacilityID, actor.UserID, actor.Role, "immunization.void", r.ID, r.PatientID, nil); err != nil {
		return domain.Record{}, err
	}
	return r, nil
}

// Reaction reports an adverse event (AEFI, KIPI) after a dose. A severe one is flagged in the audit row; routing it to the
// facility admin and to Kemenkes is the notifications module's job.
func (s *Service) Reaction(ctx context.Context, actor authctx.Principal, id string, re domain.Reaction) (domain.Record, error) {
	if !actor.HasFacility() || !domain.CanRecord(actor.Role) {
		return domain.Record{}, domain.ErrForbidden
	}
	if !uuidRe.MatchString(id) {
		return domain.Record{}, domain.ErrDoseNotFound
	}
	f := map[string]string{}
	if !slices.Contains(domain.Severities, re.Severity) {
		f["severity"] = "must be Mild, Moderate or Severe"
	}
	re.Note = strings.TrimSpace(re.Note)
	if n := utf8.RuneCountInString(re.Note); n < domain.MinTextRunes || n > domain.MaxNoteRunes {
		f["note"] = fmt.Sprintf("must be %d to %d characters", domain.MinTextRunes, domain.MaxNoteRunes)
	}
	if len(f) > 0 {
		return domain.Record{}, &domain.ValidationError{Fields: f}
	}
	r, err := s.store.SetReaction(ctx, actor.FacilityID, id, re)
	if err != nil {
		return domain.Record{}, err
	}
	if err := s.record(ctx, actor.FacilityID, actor.UserID, actor.Role, "immunization.reaction", r.ID, r.PatientID, map[string]any{"severity": re.Severity}); err != nil {
		return domain.Record{}, err
	}
	return r, nil
}
