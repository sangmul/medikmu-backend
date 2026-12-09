// Package service implements the records use cases. Authorization (role + facility) and auditing happen here, never
// only in the HTTP layer. Audit rows carry ids only: no measurements, diagnosis text or codes.
package service

import (
	"context"
	"fmt"
	"regexp"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/records/domain"
)

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

const dateLayout = "2006-01-02"

// Store is everything the records module persists. Later issues (notes, sketches, ECG) add their ports here.
type Store interface {
	domain.VitalsStore
	domain.DiagnosisStore
	domain.Icd10Store
	domain.NotesStore
	domain.SketchStore
	domain.OdontogramStore
	domain.EcgStore
	domain.SpecialtyStore
}

// Service holds the records use cases.
type Service struct {
	store     Store
	audit     audit.Recorder
	visits    domain.Visits
	patients  domain.Patients
	doctors   domain.Doctors
	links     domain.VisitLinks
	files     domain.SketchFiles
	ecgFiles  domain.EcgFiles
	labs      domain.LabSeries
	labChart  domain.LabChart
	medicines domain.Medicines
	now       func() time.Time
}

// Option customises a Service.
type Option func(*Service)

// WithClock replaces time.Now (tests).
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// WithDoctors supplies the doctors module's port: the specialty a note defaults to. Without it a note must name one.
func WithDoctors(d domain.Doctors) Option { return func(s *Service) { s.doctors = d } }

// WithVisitLinks supplies what prescriptions, lab orders and sketches (modules that read this one) attached to a
// visit, shown on the note screen. Without it those lists are empty.
func WithVisitLinks(l domain.VisitLinks) Option { return func(s *Service) { s.links = l } }

// New builds a Service. visits and patients are the consumer-side ports to the appointments and patients modules.
func New(store Store, rec audit.Recorder, visits domain.Visits, patients domain.Patients, opts ...Option) *Service {
	s := &Service{store: store, audit: rec, visits: visits, patients: patients, now: time.Now}
	for _, o := range opts {
		o(s)
	}
	return s
}

// visit loads a visit of the caller's facility, ErrNotFound otherwise.
func (s *Service) visit(ctx context.Context, who authctx.Principal, id string) (domain.VisitRef, error) {
	if !uuidRe.MatchString(id) {
		return domain.VisitRef{}, domain.ErrNotFound
	}
	return s.visits.Visit(ctx, who.FacilityID, id)
}

// patient checks that the patient belongs to the caller's facility.
func (s *Service) patient(ctx context.Context, who authctx.Principal, id string) error {
	if !uuidRe.MatchString(id) {
		return domain.ErrNotFound
	}
	ok, err := s.patients.Exists(ctx, who.FacilityID, id)
	if err != nil {
		return fmt.Errorf("check patient: %w", err)
	}
	if !ok {
		return domain.ErrNotFound
	}
	return nil
}

// record writes an audit entry about a patient's record. Callers return the error: no audit, no data.
func (s *Service) record(ctx context.Context, who authctx.Principal, action, resource, resourceID, patientID string, meta map[string]any) error {
	err := s.audit.Record(ctx, audit.Entry{
		FacilityID: who.FacilityID, ActorID: who.UserID, ActorRole: who.Role,
		Action: action, Resource: resource, ResourceID: resourceID, PatientID: patientID, Metadata: meta,
	})
	if err != nil {
		return fmt.Errorf("audit %s: %w", action, err)
	}
	return nil
}

func invalid(fields map[string]string) error { return &domain.ValidationError{Fields: fields} }

// pageLimit applies the default and rejects a limit above max.
func pageLimit(limit, def, maxLimit int) (int, error) {
	if limit == 0 {
		return def, nil
	}
	if limit < 0 || limit > maxLimit {
		return 0, invalid(map[string]string{"limit": fmt.Sprintf("must be between 1 and %d", maxLimit)})
	}
	return limit, nil
}

// validDate reports whether s is a calendar day YYYY-MM-DD.
func validDate(s string) bool {
	t, err := time.Parse(dateLayout, s)
	return err == nil && t.Format(dateLayout) == s
}
