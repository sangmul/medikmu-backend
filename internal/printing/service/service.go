// Package service renders the printable documents (#25): it authorizes the caller, reads the source data through
// domain.Source, draws the PDF, and writes one audit row per document (ids only, never the content).
package service

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/pdf"
	"github.com/sangmul/medikmu-backend/internal/printing/domain"
)

// Template versions are stamped in each PDF's metadata. Bump one when its layout changes.
const (
	RxTemplate          = "rx-1"
	LabResultTemplate   = "lab-result-1"
	RequisitionTemplate = "lab-requisition-1"
	SummaryTemplate     = "patient-summary-1"
	EcgTemplate         = "ecg-1"
)

// Service prints documents.
type Service struct {
	src   domain.Source
	audit audit.Recorder
	ident pdf.Identity
	now   func() time.Time
	loc   *time.Location
}

// Option configures a Service.
type Option func(*Service)

// WithIdentity adds the letterhead and the doctor's STR and SIP. Without it documents print without them.
func WithIdentity(i pdf.Identity) Option { return func(s *Service) { s.ident = i } }

// WithClock sets the clock (tests).
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// New builds the service. Times print in Asia/Jakarta (WIB).
func New(src domain.Source, rec audit.Recorder, opts ...Option) *Service {
	loc, err := time.LoadLocation("Asia/Jakarta")
	if err != nil {
		loc = time.FixedZone("WIB", 7*3600)
	}
	s := &Service{src: src, audit: rec, now: time.Now, loc: loc}
	for _, o := range opts {
		o(s)
	}
	return s
}

func (s *Service) record(ctx context.Context, who authctx.Principal, kind, resource, id, patientID, version string) error {
	err := s.audit.Record(ctx, audit.Entry{
		FacilityID: who.FacilityID, ActorID: who.UserID, ActorRole: who.Role,
		Action: "pdf." + kind, Resource: resource, ResourceID: id, PatientID: patientID,
		Metadata: map[string]any{"template_version": version},
	})
	if err != nil {
		return fmt.Errorf("audit pdf.%s: %w", kind, err)
	}
	return nil
}

func allowed(who authctx.Principal, roles []string) bool {
	return who.HasFacility() && slices.Contains(roles, who.Role)
}

func (s *Service) letterhead(ctx context.Context, who authctx.Principal) pdf.Letterhead {
	if s.ident == nil {
		return pdf.Letterhead{}
	}
	l, err := s.ident.Letterhead(ctx, who.FacilityID)
	if err != nil {
		return pdf.Letterhead{} // a missing letterhead must not block a clinical document
	}
	return l
}

func (s *Service) practitioner(ctx context.Context, userID string) pdf.Practitioner {
	if s.ident == nil || userID == "" {
		return pdf.Practitioner{}
	}
	p, err := s.ident.Practitioner(ctx, userID)
	if err != nil {
		return pdf.Practitioner{}
	}
	return p
}

func (s *Service) stamp(t time.Time) string { return t.In(s.loc).Format("02-01-2006 15:04") + " WIB" }

func (s *Service) stampPtr(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return s.stamp(*t)
}

// ageOf returns the age in years at now for a YYYY-MM-DD birth date; "" when unknown.
func ageOf(birth string, now time.Time) string {
	b, err := time.Parse("2006-01-02", birth)
	if err != nil {
		return ""
	}
	y := now.Year() - b.Year()
	if now.Month() < b.Month() || (now.Month() == b.Month() && now.Day() < b.Day()) {
		y--
	}
	if y < 0 {
		return ""
	}
	return fmt.Sprintf("%d years", y)
}
