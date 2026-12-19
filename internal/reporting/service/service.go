// Package service implements the reporting use cases (#53). Authorization is here; every export or patient-name read writes an
// audit row with the range and counts only. Nothing is sent to SATUSEHAT, P-Care or SIPNAP from here.
package service

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/reporting/domain"
)

const (
	roleAdmin  = "admin"
	roleDoctor = "doctor"

	// MaxRangeDays is the longest FHIR export range.
	MaxRangeDays = 93
	// NIKSystem identifies a NIK in FHIR.
	NIKSystem = "https://fhir.kemkes.go.id/id/nik"
)

var (
	dateRe  = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	monthRe = regexp.MustCompile(`^\d{4}-(0[1-9]|1[0-2])$`)
)

// Service holds the use cases.
type Service struct {
	store domain.Store
	audit audit.Recorder
	now   func() time.Time
}

// Option customises a Service.
type Option func(*Service)

// WithClock replaces time.Now (tests).
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// New returns a Service.
func New(store domain.Store, rec audit.Recorder, opts ...Option) *Service {
	s := &Service{store: store, audit: rec, now: time.Now}
	for _, o := range opts {
		o(s)
	}
	return s
}

func (s *Service) record(ctx context.Context, who authctx.Principal, action, resource string, meta map[string]any) error {
	if err := s.audit.Record(ctx, audit.Entry{FacilityID: who.FacilityID, ActorID: who.UserID, ActorRole: who.Role,
		Action: action, Resource: resource, ResourceID: who.FacilityID, Metadata: meta}); err != nil {
		return fmt.Errorf("audit %s: %w", action, err)
	}
	return nil
}

func allow(who authctx.Principal, roles ...string) error {
	if !who.HasFacility() {
		return domain.ErrForbidden
	}
	for _, r := range roles {
		if who.Role == r {
			return nil
		}
	}
	return domain.ErrForbidden
}

func (s *Service) zone(ctx context.Context, facilityID string) (*time.Location, error) {
	name, err := s.store.Timezone(ctx, facilityID)
	if err != nil {
		return nil, err
	}
	if name != "" {
		if loc, err := time.LoadLocation(name); err == nil {
			return loc, nil
		}
	}
	if loc, err := time.LoadLocation("Asia/Jakarta"); err == nil {
		return loc, nil
	}
	return time.FixedZone("WIB", 7*3600), nil
}

func parseDay(v string, loc *time.Location) (time.Time, bool) {
	if !dateRe.MatchString(v) {
		return time.Time{}, false
	}
	t, err := time.ParseInLocation("2006-01-02", v, loc)
	return t, err == nil && t.Format("2006-01-02") == v
}

func invalid(f map[string]string) error { return &domain.ValidationError{Fields: f} }

// --- readiness ---

// Readiness reports the NIK coverage and lists patients who still need one. Admin and doctor. Audited because it reads names.
func (s *Service) Readiness(ctx context.Context, who authctx.Principal, limit int, cursor string) (domain.Readiness, error) {
	if err := allow(who, roleAdmin, roleDoctor); err != nil {
		return domain.Readiness{}, err
	}
	if limit < 0 || limit > 100 {
		return domain.Readiness{}, invalid(map[string]string{"limit": "must be 1 to 100"})
	}
	loc, err := s.zone(ctx, who.FacilityID)
	if err != nil {
		return domain.Readiness{}, err
	}
	today := s.now().In(loc)
	today = time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, time.UTC)
	r, err := s.store.Readiness(ctx, who.FacilityID, today, limit, cursor)
	if errors.Is(err, domain.ErrBadCursor) {
		return domain.Readiness{}, invalid(map[string]string{"cursor": "invalid"})
	}
	if err != nil {
		return domain.Readiness{}, err
	}
	if err := s.record(ctx, who, "satusehat.readiness.read", "satusehat_readiness", map[string]any{"listed": len(r.Missing), "missing": r.MissingCount}); err != nil {
		return domain.Readiness{}, err
	}
	return r, nil
}

// --- FHIR bundle ---

// FHIR builds a collection bundle of finished visits in the range. Admin only. Audited with the range and counts.
func (s *Service) FHIR(ctx context.Context, who authctx.Principal, from, to string) (map[string]any, int, error) {
	if err := allow(who, roleAdmin); err != nil {
		return nil, 0, err
	}
	loc, err := s.zone(ctx, who.FacilityID)
	if err != nil {
		return nil, 0, err
	}
	bad := map[string]string{}
	f, okF := parseDay(from, loc)
	t, okT := parseDay(to, loc)
	if !okF {
		bad["from"] = "required, YYYY-MM-DD"
	}
	if !okT {
		bad["to"] = "required, YYYY-MM-DD"
	}
	if okF && okT {
		switch {
		case t.Before(f):
			bad["to"] = "must not be before from"
		case t.Sub(f).Hours()/24+1 > MaxRangeDays:
			bad["to"] = fmt.Sprintf("the range is at most %d days", MaxRangeDays)
		}
	}
	if len(bad) > 0 {
		return nil, 0, invalid(bad)
	}
	data, err := s.store.FHIR(ctx, who.FacilityID, f, t.AddDate(0, 0, 1))
	if errors.Is(err, domain.ErrTooMany) {
		return nil, 0, invalid(map[string]string{"to": fmt.Sprintf("more than %d visits: use a shorter range", domain.MaxVisits)})
	}
	if err != nil {
		return nil, 0, err
	}
	bundle := buildBundle(data, loc)
	conditions := 0
	for _, v := range data.Visits {
		conditions += len(v.Diagnoses)
	}
	if err := s.record(ctx, who, "satusehat.export", "satusehat_bundle", map[string]any{"from": from, "to": to, "patients": len(data.Patients), "encounters": len(data.Visits),
		"conditions": conditions, "skipped_patients": data.SkippedPatients}); err != nil {
		return nil, 0, err
	}
	return bundle, data.SkippedPatients, nil
}

func buildBundle(d domain.FHIRData, loc *time.Location) map[string]any {
	entries := make([]any, 0, len(d.Patients)+len(d.Visits)*2)
	gender := map[string]string{"F": "female", "M": "male"}
	for _, p := range d.Patients {
		entries = append(entries, map[string]any{"resource": map[string]any{
			"resourceType": "Patient", "id": p.ID,
			"identifier": []any{map[string]any{"system": NIKSystem, "value": p.NIK}},
			"name":       []any{map[string]any{"text": p.Name}}, "gender": gender[p.Sex], "birthDate": p.BirthDate}})
	}
	for _, v := range d.Visits {
		period := map[string]any{"start": v.Start.In(loc).Format(time.RFC3339)}
		if v.End != nil {
			period["end"] = v.End.In(loc).Format(time.RFC3339)
		}
		entries = append(entries, map[string]any{"resource": map[string]any{
			"resourceType": "Encounter", "id": v.ID, "status": "finished",
			"class":   map[string]any{"system": "http://terminology.hl7.org/CodeSystem/v3-ActCode", "code": "AMB", "display": "ambulatory"},
			"subject": map[string]any{"reference": "Patient/" + v.PatientID}, "period": period}})
		for _, dx := range v.Diagnoses {
			entries = append(entries, map[string]any{"resource": map[string]any{
				"resourceType": "Condition", "id": dx.ID,
				"clinicalStatus": map[string]any{"coding": []any{map[string]any{"system": "http://terminology.hl7.org/CodeSystem/condition-clinical", "code": "active"}}},
				"code":           map[string]any{"coding": []any{map[string]any{"system": "http://hl7.org/fhir/sid/icd-10", "code": dx.Code}}},
				"subject":        map[string]any{"reference": "Patient/" + v.PatientID}, "encounter": map[string]any{"reference": "Encounter/" + v.ID}}})
		}
	}
	return map[string]any{"resourceType": "Bundle", "type": "collection", "entry": entries}
}

// --- visit report ---

// VisitReport is the monthly visits by doctor and payer.
type VisitReport struct {
	Month string
	Rows  []domain.VisitRow
	Total int
}

// Visits counts the completed visits of a month by doctor and payer. Admin and doctor.
func (s *Service) Visits(ctx context.Context, who authctx.Principal, month string) (VisitReport, error) {
	if err := allow(who, roleAdmin, roleDoctor); err != nil {
		return VisitReport{}, err
	}
	if !monthRe.MatchString(month) {
		return VisitReport{}, invalid(map[string]string{"month": "required, YYYY-MM"})
	}
	loc, err := s.zone(ctx, who.FacilityID)
	if err != nil {
		return VisitReport{}, err
	}
	first, ok := parseDay(month+"-01", loc)
	if !ok {
		return VisitReport{}, invalid(map[string]string{"month": "required, YYYY-MM"})
	}
	rows, err := s.store.Visits(ctx, who.FacilityID, first, first.AddDate(0, 1, 0))
	if err != nil {
		return VisitReport{}, err
	}
	out := VisitReport{Month: month, Rows: rows}
	for _, r := range rows {
		out.Total += r.Visits
	}
	if err := s.record(ctx, who, "report.visits.read", "visit_report", map[string]any{"month": month, "rows": len(rows), "total": out.Total}); err != nil {
		return VisitReport{}, err
	}
	return out, nil
}

// --- evidence ---

// Evidence returns the counts beside the manual ticks of the standards page. Admin only.
func (s *Service) Evidence(ctx context.Context, who authctx.Principal) (domain.Evidence, error) {
	if err := allow(who, roleAdmin); err != nil {
		return domain.Evidence{}, err
	}
	e, err := s.store.Evidence(ctx, who.FacilityID)
	if err != nil {
		return domain.Evidence{}, err
	}
	if err := s.record(ctx, who, "report.evidence.read", "evidence_report", nil); err != nil {
		return domain.Evidence{}, err
	}
	return e, nil
}
