// Package service implements the quality use cases (#52): incident reports, hand hygiene rounds and the medical waste log.
// Authorization is here. Reports are append-only; incident text is medical-adjacent, so it is never logged and every read and
// write leaves an audit row with ids only.
package service

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/quality/domain"
)

var (
	anyStaff    = map[string]bool{"admin": true, "doctor": true, "nurse": true, "staff": true, "pharmacist": true, "finance": true}
	adminDoctor = map[string]bool{"admin": true, "doctor": true}
	wasteReader = map[string]bool{"admin": true, "doctor": true, "nurse": true}
	uuidRe      = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	dateRe      = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	timeRe      = regexp.MustCompile(`^([01]\d|2[0-3]):[0-5]\d$`)
	monthRe     = regexp.MustCompile(`^\d{4}-(0[1-9]|1[0-2])$`)
)

// MaxExport is the most rows a CSV export carries.
const MaxExport = 10000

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

// Today is the Asia/Jakarta day.
func (s *Service) Today() string { return s.now().In(s.zone).Format("2006-01-02") }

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

func tooLong(s string, n int) bool { return utf8.RuneCountInString(s) > n }

func invalid(fields map[string]string) error { return &domain.ValidationError{Fields: fields} }

// SeesPatients reports whether the role may see patient identity on incidents.
func SeesPatients(role string) bool { return adminDoctor[role] }

// --- incidents ---

// ReportInput is a POST /incidents.
type ReportInput struct {
	Date, Time, Type, Category, Grade, Location, PatientID, Description, ImmediateAction string
}

// Report files an incident.
func (s *Service) Report(ctx context.Context, who authctx.Principal, in ReportInput) (domain.Incident, error) {
	if err := allow(who, anyStaff); err != nil {
		return domain.Incident{}, err
	}
	in.Location, in.Description, in.ImmediateAction = strings.TrimSpace(in.Location), strings.TrimSpace(in.Description), strings.TrimSpace(in.ImmediateAction)
	bad := map[string]string{}
	today := s.Today()
	if !validDate(in.Date) {
		bad["date"] = "must be a real date (YYYY-MM-DD)"
	} else if in.Date > today {
		bad["date"] = "must not be in the future"
	}
	if in.Time != "" && !timeRe.MatchString(in.Time) {
		bad["time"] = "must be HH:MM"
	}
	if !domain.Contains(domain.IncidentTypes, in.Type) {
		bad["type"] = "unknown incident type"
	}
	if !domain.Contains(domain.IncidentCategories, in.Category) {
		bad["category"] = "unknown category"
	}
	switch {
	case !domain.Contains(domain.Grades, in.Grade):
		bad["grade"] = "must be blue, green, yellow or red"
	case in.Type == "Sentinel":
		if in.Grade != "red" {
			bad["grade"] = "a sentinel event is graded red"
		}
	}
	if in.Location == "" {
		bad["location"] = "required"
	} else if tooLong(in.Location, 120) {
		bad["location"] = "at most 120 characters"
	}
	if utf8.RuneCountInString(in.Description) < 10 {
		bad["description"] = "at least 10 characters"
	} else if tooLong(in.Description, 2000) {
		bad["description"] = "at most 2000 characters"
	}
	if in.ImmediateAction == "" {
		bad["immediate_action"] = "required (write None if nothing was needed)"
	} else if tooLong(in.ImmediateAction, 1000) {
		bad["immediate_action"] = "at most 1000 characters"
	}
	if in.PatientID != "" && in.Type == "KPC" {
		bad["patient_id"] = "an unsafe condition does not name a patient"
	}
	if len(bad) > 0 {
		return domain.Incident{}, invalid(bad)
	}
	if in.PatientID != "" {
		ok, err := s.patients.Exists(ctx, who.FacilityID, in.PatientID)
		if err != nil {
			return domain.Incident{}, fmt.Errorf("patient check: %w", err)
		}
		if !ok {
			return domain.Incident{}, domain.ErrPatientNotFound
		}
	}
	if in.Type == "Sentinel" {
		in.Grade = "red"
	}
	due, err := domain.DueDate(in.Date, in.Grade)
	if err != nil {
		return domain.Incident{}, invalid(map[string]string{"date": "must be a real date (YYYY-MM-DD)"})
	}
	inc, err := s.store.InsertIncident(ctx, domain.Incident{FacilityID: who.FacilityID, Date: in.Date, Time: in.Time, ReportedAt: s.now().UTC(), ReportedBy: domain.Person{ID: who.UserID},
		Type: in.Type, Category: in.Category, Grade: in.Grade, Location: in.Location, PatientID: in.PatientID, Description: in.Description, ImmediateAction: in.ImmediateAction, DueDate: due})
	if err != nil {
		return domain.Incident{}, err
	}
	if err := s.record(ctx, who, "incident.create", "incident", inc.ID, map[string]any{"type": inc.Type, "grade": inc.Grade, "has_patient": inc.PatientID != ""}); err != nil {
		return domain.Incident{}, err
	}
	return inc, nil
}

// IncidentList is a page of incidents, with identities already removed for roles that may not see them.
type IncidentList struct {
	domain.IncidentPage
	Today string
}

// IncidentQuery filters the incident register.
type IncidentQuery struct {
	Status, From, To, Type, Category, Grade, Query, Cursor string
	Limit                                                  int
	CSV                                                    bool
}

func (s *Service) incidentFilter(q IncidentQuery) (domain.IncidentFilter, error) {
	bad := map[string]string{}
	switch q.Status {
	case "", domain.StatusReported, domain.StatusInvestigating, domain.StatusClosed, domain.StatusOpen, domain.StatusOverdue:
	default:
		bad["status"] = "must be reported, investigating, closed, open or overdue"
	}
	for k, v := range map[string]string{"from": q.From, "to": q.To} {
		if v != "" && !validDate(v) {
			bad[k] = "must be a date (YYYY-MM-DD)"
		}
	}
	if q.Type != "" && !domain.Contains(domain.IncidentTypes, q.Type) {
		bad["type"] = "unknown incident type"
	}
	if q.Category != "" && !domain.Contains(domain.IncidentCategories, q.Category) {
		bad["category"] = "unknown category"
	}
	if q.Grade != "" && !domain.Contains(domain.Grades, q.Grade) {
		bad["grade"] = "must be blue, green, yellow or red"
	}
	if tooLong(q.Query, 80) {
		bad["q"] = "at most 80 characters"
	}
	if len(bad) > 0 {
		return domain.IncidentFilter{}, invalid(bad)
	}
	f := domain.IncidentFilter{Status: q.Status, From: q.From, To: q.To, Type: q.Type, Category: q.Category, Grade: q.Grade, Query: strings.TrimSpace(q.Query),
		Today: s.Today(), Cursor: q.Cursor, Limit: q.Limit}
	if q.CSV {
		f.Limit, f.Cursor = MaxExport, ""
	}
	return f, nil
}

// Incidents lists the register. Any staff role; patient identity only for admin and doctor; a CSV export only for them too.
func (s *Service) Incidents(ctx context.Context, who authctx.Principal, q IncidentQuery) (IncidentList, error) {
	if err := allow(who, anyStaff); err != nil {
		return IncidentList{}, err
	}
	if q.CSV && !adminDoctor[who.Role] {
		return IncidentList{}, domain.ErrForbidden
	}
	f, err := s.incidentFilter(q)
	if err != nil {
		return IncidentList{}, err
	}
	page, err := s.store.ListIncidents(ctx, who.FacilityID, f)
	if errors.Is(err, domain.ErrBadCursor) {
		return IncidentList{}, invalid(map[string]string{"cursor": "invalid"})
	}
	if err != nil {
		return IncidentList{}, err
	}
	if !adminDoctor[who.Role] {
		for i := range page.Incidents {
			page.Incidents[i].PatientID, page.Incidents[i].PatientName = "", ""
		}
	}
	action := "incident.read"
	if q.CSV {
		action = "incident.export"
	}
	if err := s.record(ctx, who, action, "incident_register", who.FacilityID, map[string]any{"status": f.Status, "type": f.Type, "category": f.Category, "grade": f.Grade,
		"from": f.From, "to": f.To, "has_query": f.Query != "", "count": len(page.Incidents)}); err != nil {
		return IncidentList{}, err
	}
	return IncidentList{IncidentPage: page, Today: f.Today}, nil
}

// StartReview moves an incident to investigating. Admin and doctor.
func (s *Service) StartReview(ctx context.Context, who authctx.Principal, id string) (domain.Incident, error) {
	if err := allow(who, adminDoctor); err != nil {
		return domain.Incident{}, err
	}
	if !uuidRe.MatchString(id) {
		return domain.Incident{}, domain.ErrIncidentNotFound
	}
	inc, err := s.store.StartReview(ctx, who.FacilityID, id, who.UserID, s.now().UTC())
	if err != nil {
		return domain.Incident{}, err
	}
	if err := s.record(ctx, who, "incident.review.start", "incident", inc.ID, nil); err != nil {
		return domain.Incident{}, err
	}
	return s.visible(who, inc), nil
}

// Close closes an incident after its review. Admin and doctor.
func (s *Service) Close(ctx context.Context, who authctx.Principal, id, rootCause, corrective string) (domain.Incident, error) {
	if err := allow(who, adminDoctor); err != nil {
		return domain.Incident{}, err
	}
	if !uuidRe.MatchString(id) {
		return domain.Incident{}, domain.ErrIncidentNotFound
	}
	rootCause, corrective = strings.TrimSpace(rootCause), strings.TrimSpace(corrective)
	bad := map[string]string{}
	for k, v := range map[string]string{"root_cause": rootCause, "corrective_action": corrective} {
		switch n := utf8.RuneCountInString(v); {
		case n < 5:
			bad[k] = "at least 5 characters"
		case n > 2000:
			bad[k] = "at most 2000 characters"
		}
	}
	if len(bad) > 0 {
		return domain.Incident{}, invalid(bad)
	}
	inc, err := s.store.CloseIncident(ctx, who.FacilityID, id, who.UserID, rootCause, corrective, s.now().UTC())
	if err != nil {
		return domain.Incident{}, err
	}
	if err := s.record(ctx, who, "incident.close", "incident", inc.ID, nil); err != nil {
		return domain.Incident{}, err
	}
	return s.visible(who, inc), nil
}

func (s *Service) visible(who authctx.Principal, inc domain.Incident) domain.Incident {
	if !adminDoctor[who.Role] {
		inc.PatientID, inc.PatientName = "", ""
	}
	return inc
}

// OpenIncidents counts the not-closed and the overdue incidents of a facility, for the compliance summary (a trusted in-process
// call: the caller authorizes).
func (s *Service) OpenIncidents(ctx context.Context, facilityID string) (open, overdue int, err error) {
	return s.store.OpenIncidentCounts(ctx, facilityID, s.Today())
}

// OverdueWaste counts stored waste past its limit, for the compliance summary (a trusted in-process call).
func (s *Service) OverdueWaste(ctx context.Context, facilityID string) (int, error) {
	return s.store.OverdueWasteCount(ctx, facilityID, s.Today())
}

// --- hand hygiene ---

// HygieneInput is a POST /hand-hygiene-audits.
type HygieneInput struct {
	Date, Unit, Observer, Notes string
	Observed, Compliant         int
}

// AddHygiene records an observation round. Any staff role.
func (s *Service) AddHygiene(ctx context.Context, who authctx.Principal, in HygieneInput) (domain.HandHygieneAudit, error) {
	if err := allow(who, anyStaff); err != nil {
		return domain.HandHygieneAudit{}, err
	}
	in.Observer, in.Notes = strings.TrimSpace(in.Observer), strings.TrimSpace(in.Notes)
	bad := map[string]string{}
	if !validDate(in.Date) {
		bad["date"] = "must be a real date (YYYY-MM-DD)"
	} else if in.Date > s.Today() {
		bad["date"] = "must not be in the future"
	}
	if !domain.Contains(domain.HygieneUnits, in.Unit) {
		bad["unit"] = "unknown unit"
	}
	if in.Observer == "" {
		bad["observer"] = "required"
	} else if tooLong(in.Observer, 120) {
		bad["observer"] = "at most 120 characters"
	}
	if in.Observed < 1 || in.Observed > 100000 {
		bad["observed"] = "must be 1 or more"
	}
	if in.Compliant < 0 || in.Compliant > in.Observed {
		bad["compliant"] = "must be between 0 and the number observed"
	}
	if tooLong(in.Notes, 500) {
		bad["notes"] = "at most 500 characters"
	}
	if len(bad) > 0 {
		return domain.HandHygieneAudit{}, invalid(bad)
	}
	a, err := s.store.InsertHygiene(ctx, domain.HandHygieneAudit{FacilityID: who.FacilityID, Date: in.Date, Unit: in.Unit, Observer: in.Observer, Observed: in.Observed,
		Compliant: in.Compliant, Notes: in.Notes, RecordedAt: s.now().UTC()}, who.UserID)
	if err != nil {
		return domain.HandHygieneAudit{}, err
	}
	if err := s.record(ctx, who, "hh.audit.create", "hand_hygiene_audit", a.ID, map[string]any{"unit": a.Unit}); err != nil {
		return domain.HandHygieneAudit{}, err
	}
	return a, nil
}

// HygieneQuery filters the rounds.
type HygieneQuery struct {
	From, To, Unit, Month, Cursor string
	Limit                         int
	CSV                           bool
}

// HygieneList is GET /hand-hygiene-audits.
type HygieneList struct {
	Audits    []domain.HandHygieneAudit
	Next      string
	MonthRate *domain.MonthRate
}

// Hygiene lists the rounds. Admin and doctor.
func (s *Service) Hygiene(ctx context.Context, who authctx.Principal, q HygieneQuery) (HygieneList, error) {
	if err := allow(who, adminDoctor); err != nil {
		return HygieneList{}, err
	}
	bad := map[string]string{}
	for k, v := range map[string]string{"from": q.From, "to": q.To} {
		if v != "" && !validDate(v) {
			bad[k] = "must be a date (YYYY-MM-DD)"
		}
	}
	if q.Unit != "" && !domain.Contains(domain.HygieneUnits, q.Unit) {
		bad["unit"] = "unknown unit"
	}
	if q.Month != "" && !monthRe.MatchString(q.Month) {
		bad["month"] = "must be YYYY-MM"
	}
	if len(bad) > 0 {
		return HygieneList{}, invalid(bad)
	}
	f := domain.HygieneFilter{From: q.From, To: q.To, Unit: q.Unit, Cursor: q.Cursor, Limit: q.Limit}
	if q.CSV {
		f.Limit, f.Cursor = MaxExport, ""
	}
	audits, next, err := s.store.ListHygiene(ctx, who.FacilityID, f)
	if errors.Is(err, domain.ErrBadCursor) {
		return HygieneList{}, invalid(map[string]string{"cursor": "invalid"})
	}
	if err != nil {
		return HygieneList{}, err
	}
	out := HygieneList{Audits: audits, Next: next}
	if q.Month != "" {
		m, err := s.store.HygieneMonth(ctx, who.FacilityID, q.Month, q.Unit)
		if err != nil {
			return HygieneList{}, err
		}
		out.MonthRate = &m
	}
	return out, nil
}

// --- waste ---

// WasteInput is a POST /waste-entries.
type WasteInput struct {
	Date, Category, StoredAt string
	KG                       float64
}

// LogWaste records waste. Any staff role.
func (s *Service) LogWaste(ctx context.Context, who authctx.Principal, in WasteInput) (domain.WasteEntry, error) {
	if err := allow(who, anyStaff); err != nil {
		return domain.WasteEntry{}, err
	}
	in.StoredAt = strings.TrimSpace(in.StoredAt)
	bad := map[string]string{}
	if !validDate(in.Date) {
		bad["date"] = "must be a real date (YYYY-MM-DD)"
	} else if in.Date > s.Today() {
		bad["date"] = "must not be in the future"
	}
	if !domain.Contains(domain.WasteCategory, in.Category) {
		bad["category"] = "unknown waste category"
	}
	switch {
	case math.IsNaN(in.KG) || in.KG <= 0 || in.KG > 500:
		bad["kg"] = "must be above 0 and at most 500"
	case math.Abs(in.KG*100-math.Round(in.KG*100)) > 1e-6:
		bad["kg"] = "at most 2 decimals"
	}
	if in.StoredAt == "" {
		bad["stored_at"] = "required"
	} else if tooLong(in.StoredAt, 120) {
		bad["stored_at"] = "at most 120 characters"
	}
	if len(bad) > 0 {
		return domain.WasteEntry{}, invalid(bad)
	}
	w, err := s.store.InsertWaste(ctx, domain.WasteEntry{FacilityID: who.FacilityID, Date: in.Date, Category: in.Category, KG: math.Round(in.KG*100) / 100,
		StoredAt: in.StoredAt, RecordedAt: s.now().UTC()}, who.UserID)
	if err != nil {
		return domain.WasteEntry{}, err
	}
	if err := s.record(ctx, who, "waste.create", "waste_entry", w.ID, map[string]any{"category": w.Category}); err != nil {
		return domain.WasteEntry{}, err
	}
	return w, nil
}

// WasteQuery filters the waste log.
type WasteQuery struct {
	Status, Category, From, To, Cursor string
	Limit                              int
	CSV                                bool
}

// WasteList is GET /waste-entries.
type WasteList struct {
	domain.WastePage
	Today string
}

// Waste lists the waste log. Admin, doctor and nurse.
func (s *Service) Waste(ctx context.Context, who authctx.Principal, q WasteQuery) (WasteList, error) {
	if err := allow(who, wasteReader); err != nil {
		return WasteList{}, err
	}
	bad := map[string]string{}
	switch q.Status {
	case "", "stored", "handed_over", "overdue":
	default:
		bad["status"] = "must be stored, handed_over or overdue"
	}
	if q.Category != "" && !domain.Contains(domain.WasteCategory, q.Category) {
		bad["category"] = "unknown waste category"
	}
	for k, v := range map[string]string{"from": q.From, "to": q.To} {
		if v != "" && !validDate(v) {
			bad[k] = "must be a date (YYYY-MM-DD)"
		}
	}
	if len(bad) > 0 {
		return WasteList{}, invalid(bad)
	}
	f := domain.WasteFilter{Status: q.Status, Category: q.Category, From: q.From, To: q.To, Today: s.Today(), Cursor: q.Cursor, Limit: q.Limit}
	if q.CSV {
		f.Limit, f.Cursor = MaxExport, ""
	}
	page, err := s.store.ListWaste(ctx, who.FacilityID, f)
	if errors.Is(err, domain.ErrBadCursor) {
		return WasteList{}, invalid(map[string]string{"cursor": "invalid"})
	}
	if err != nil {
		return WasteList{}, err
	}
	return WasteList{WastePage: page, Today: f.Today}, nil
}

// HandOverInput is a POST /waste-entries/{id}/handover.
type HandOverInput struct{ Date, Transporter, Manifest string }

// HandOver hands waste over to a transporter. Admin, doctor and nurse.
func (s *Service) HandOver(ctx context.Context, who authctx.Principal, id string, in HandOverInput) (domain.WasteEntry, error) {
	if err := allow(who, wasteReader); err != nil {
		return domain.WasteEntry{}, err
	}
	if !uuidRe.MatchString(id) {
		return domain.WasteEntry{}, domain.ErrEntryNotFound
	}
	in.Transporter, in.Manifest = strings.TrimSpace(in.Transporter), strings.TrimSpace(in.Manifest)
	bad := map[string]string{}
	if in.Transporter == "" {
		bad["transporter"] = "required"
	} else if tooLong(in.Transporter, 120) {
		bad["transporter"] = "at most 120 characters"
	}
	if in.Manifest == "" {
		bad["manifest"] = "required"
	} else if tooLong(in.Manifest, 60) {
		bad["manifest"] = "at most 60 characters"
	}
	if !validDate(in.Date) {
		bad["date"] = "must be a real date (YYYY-MM-DD)"
	} else if in.Date > s.Today() {
		bad["date"] = "must not be in the future"
	}
	if len(bad) > 0 {
		return domain.WasteEntry{}, invalid(bad)
	}
	w, err := s.store.HandOver(ctx, who.FacilityID, id, who.UserID, domain.Handover{Date: in.Date, Transporter: in.Transporter, Manifest: in.Manifest})
	if errors.Is(err, domain.ErrBeforeStorage) {
		return domain.WasteEntry{}, invalid(map[string]string{"date": "must not be before the storage date"})
	}
	if err != nil {
		return domain.WasteEntry{}, err
	}
	if err := s.record(ctx, who, "waste.handover", "waste_entry", w.ID, nil); err != nil {
		return domain.WasteEntry{}, err
	}
	return w, nil
}
