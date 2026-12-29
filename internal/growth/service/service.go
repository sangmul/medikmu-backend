// Package service implements the growth use cases (#32). Z-scores and categories are computed on read from the stored
// raw measurements, so a table fix applies retroactively. Staff read and write one facility's children; the patient app
// reads through the active links of a family member the caller owns.
package service

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/growth/domain"
	"github.com/sangmul/medikmu-backend/internal/growth/who"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

var (
	uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	wib    = time.FixedZone("WIB", 7*3600)
)

// Service holds the growth use cases.
type Service struct {
	store    domain.Store
	patients domain.Patients
	members  domain.Members
	tables   *who.Tables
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
func New(store domain.Store, patients domain.Patients, tables *who.Tables, rec audit.Recorder, opts ...Option) *Service {
	s := &Service{store: store, patients: patients, tables: tables, audit: rec, now: time.Now}
	for _, o := range opts {
		o(s)
	}
	return s
}

// Row is a measurement with its indicators.
type Row struct {
	domain.Measurement
	Results      []domain.Result
	FacilityName string
}

func (s *Service) reading(m domain.Measurement, sex string) domain.Reading {
	return domain.Reading{AgeDays: m.AgeDays, Sex: who.Sex(sex), WeightKg: m.WeightKg, LengthCm: m.LengthCm, HeadCm: m.HeadCm, Lying: m.Lying}
}

func (s *Service) row(m domain.Measurement, sex string) Row {
	return Row{Measurement: m, Results: domain.Assess(s.tables, s.reading(m, sex))}
}

func (s *Service) record(ctx context.Context, facilityID, actorID, role, action, resource, resourceID, patientID string) error {
	err := s.audit.Record(ctx, audit.Entry{FacilityID: facilityID, ActorID: actorID, ActorRole: role, Action: action, Resource: resource, ResourceID: resourceID, PatientID: patientID})
	if err != nil {
		return fmt.Errorf("audit %s: %w", action, err)
	}
	return nil
}

func (s *Service) subject(ctx context.Context, actor authctx.Principal, patientID string) (domain.Subject, error) {
	if !actor.HasFacility() || !domain.CanRead(actor.Role) {
		return domain.Subject{}, domain.ErrForbidden
	}
	if !uuidRe.MatchString(patientID) {
		return domain.Subject{}, domain.ErrPatientNotFound
	}
	return s.patients.Subject(ctx, actor.FacilityID, patientID)
}

func parseDate(v string) (time.Time, bool) {
	t, err := time.Parse(time.DateOnly, v)
	return t, err == nil
}

// Input is POST /patients/{id}/growth/measurements.
type Input struct {
	Date      string
	WeightKg  *float64
	LengthCm  *float64
	HeadCm    *float64
	Lying     bool
	Note      string
	Confirmed bool
}

func inRange(v *float64, lo, hi float64) bool {
	return v == nil || (!math.IsNaN(*v) && *v >= lo && *v <= hi)
}

// Create records a measurement (admin, doctor, nurse). Errors: ErrPatientNotFound, ErrBirthDateMissing, ErrMeasurementExists,
// *domain.ValidationError, *domain.UnlikelyError (a flagged value that was not confirmed).
func (s *Service) Create(ctx context.Context, actor authctx.Principal, patientID string, in Input) (Row, error) {
	sub, err := s.subject(ctx, actor, patientID)
	if err != nil {
		return Row{}, err
	}
	if sub.BirthDate == "" {
		return Row{}, domain.ErrBirthDateMissing
	}
	f := map[string]string{}
	birth, _ := parseDate(sub.BirthDate)
	date, ok := parseDate(in.Date)
	var age int
	switch {
	case !ok:
		f["date"] = "format YYYY-MM-DD"
	case in.Date > s.now().In(wib).Format(time.DateOnly):
		f["date"] = "cannot be in the future"
	default:
		age = domain.AgeDays(birth, date)
		if age < 0 {
			f["date"] = "is before the date of birth"
		} else if age > who.MaxDay {
			f["date"] = "the WHO standards used here stop at about 5 years (61 months)"
		}
	}
	if in.WeightKg == nil && in.LengthCm == nil && in.HeadCm == nil {
		f["weight_kg"] = "enter at least a weight, a length or height, or a head circumference"
	}
	if !inRange(in.WeightKg, domain.MinWeightKg, domain.MaxWeightKg) {
		f["weight_kg"] = fmt.Sprintf("must be between %g and %g", domain.MinWeightKg, domain.MaxWeightKg)
	}
	if !inRange(in.LengthCm, domain.MinLengthCm, domain.MaxLengthCm) {
		f["length_cm"] = fmt.Sprintf("must be between %g and %g", domain.MinLengthCm, domain.MaxLengthCm)
	}
	if !inRange(in.HeadCm, domain.MinHeadCm, domain.MaxHeadCm) {
		f["head_cm"] = fmt.Sprintf("must be between %g and %g", domain.MinHeadCm, domain.MaxHeadCm)
	}
	in.Note = strings.TrimSpace(in.Note)
	if utf8.RuneCountInString(in.Note) > domain.MaxNoteRunes {
		f["note"] = fmt.Sprintf("must be at most %d characters", domain.MaxNoteRunes)
	}
	if len(f) > 0 {
		return Row{}, &domain.ValidationError{Fields: f}
	}
	m := domain.Measurement{FacilityID: actor.FacilityID, PatientID: sub.ID, Date: in.Date, AgeDays: age, WeightKg: in.WeightKg, LengthCm: in.LengthCm, HeadCm: in.HeadCm,
		Lying: in.Lying, Note: in.Note, RecordedBy: actor.UserID, RecordedAt: s.now().UTC()}
	row := s.row(m, sub.Sex)
	var flagged []domain.Result
	for _, r := range row.Results {
		if r.Flagged {
			flagged = append(flagged, r)
		}
	}
	if len(flagged) > 0 && !in.Confirmed {
		return Row{}, &domain.UnlikelyError{Results: flagged}
	}
	saved, err := s.store.Create(ctx, m)
	if err != nil {
		return Row{}, err
	}
	if err := s.record(ctx, actor.FacilityID, actor.UserID, actor.Role, "growth.create", "growth_measurement", saved.ID, sub.ID); err != nil {
		return Row{}, err
	}
	return s.row(saved, sub.Sex), nil
}

// ListQuery is GET /patients/{id}/growth/measurements.
type ListQuery struct {
	From, To      string
	IncludeVoided bool
}

func dateFilter(f map[string]string, name, v string) {
	if v == "" {
		return
	}
	if _, ok := parseDate(v); !ok {
		f[name] = "format YYYY-MM-DD"
	}
}

// List returns a child's measurements ascending by date (admin, doctor, nurse). Audited.
func (s *Service) List(ctx context.Context, actor authctx.Principal, patientID string, q ListQuery) ([]Row, error) {
	sub, err := s.subject(ctx, actor, patientID)
	if err != nil {
		return nil, err
	}
	f := map[string]string{}
	dateFilter(f, "from", q.From)
	dateFilter(f, "to", q.To)
	if len(f) > 0 {
		return nil, &domain.ValidationError{Fields: f}
	}
	ms, err := s.store.List(ctx, actor.FacilityID, sub.ID, q.From, q.To, q.IncludeVoided)
	if err != nil {
		return nil, err
	}
	if err := s.record(ctx, actor.FacilityID, actor.UserID, actor.Role, "growth.read", "growth_measurement", "", sub.ID); err != nil {
		return nil, err
	}
	out := make([]Row, len(ms))
	for i, m := range ms {
		out[i] = s.row(m, sub.Sex)
	}
	return out, nil
}

// Void marks a measurement as entered by mistake (admin, doctor). The row is kept. Errors: ErrMeasurementNotFound,
// ErrAlreadyVoided, *domain.ValidationError.
func (s *Service) Void(ctx context.Context, actor authctx.Principal, id, reason string) (Row, error) {
	if !actor.HasFacility() || !domain.CanVoid(actor.Role) {
		return Row{}, domain.ErrForbidden
	}
	if !uuidRe.MatchString(id) {
		return Row{}, domain.ErrMeasurementNotFound
	}
	reason = strings.TrimSpace(reason)
	if n := utf8.RuneCountInString(reason); n < domain.MinVoidReasonRunes || n > domain.MaxVoidReasonRunes {
		return Row{}, &domain.ValidationError{Fields: map[string]string{"reason": fmt.Sprintf("must be %d to %d characters", domain.MinVoidReasonRunes, domain.MaxVoidReasonRunes)}}
	}
	m, err := s.store.Get(ctx, actor.FacilityID, id)
	if err != nil {
		return Row{}, err
	}
	sub, err := s.patients.Subject(ctx, actor.FacilityID, m.PatientID)
	if err != nil {
		return Row{}, err
	}
	m, err = s.store.Void(ctx, actor.FacilityID, id, actor.UserID, reason, s.now().UTC())
	if err != nil {
		return Row{}, err
	}
	if err := s.record(ctx, actor.FacilityID, actor.UserID, actor.Role, "growth.void", "growth_measurement", m.ID, m.PatientID); err != nil {
		return Row{}, err
	}
	return s.row(m, sub.Sex), nil
}
