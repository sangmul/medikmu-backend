// Package service implements the radiology use cases (#68). Roles are checked here, not only in the handler.
package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/radiology/domain"
)

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// Service holds the use cases.
type Service struct {
	store    domain.Store
	stays    domain.Stays
	staff    domain.Staff
	patients domain.Patients
	audit    audit.Recorder
	now      func() time.Time
	loc      *time.Location
}

// Option customises a Service.
type Option func(*Service)

// WithClock replaces time.Now (tests).
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// WithPatients lets an order name a registered patient.
func WithPatients(p domain.Patients) Option { return func(s *Service) { s.patients = p } }

// New builds a Service.
func New(store domain.Store, stays domain.Stays, staff domain.Staff, rec audit.Recorder, opts ...Option) *Service {
	loc, err := time.LoadLocation("Asia/Jakarta")
	if err != nil {
		loc = time.FixedZone("WIB", 7*3600)
	}
	s := &Service{store: store, stays: stays, staff: staff, audit: rec, now: time.Now, loc: loc}
	for _, o := range opts {
		o(s)
	}
	return s
}

var (
	readRoles   = []string{domain.RoleDoctor, domain.RoleNurse, domain.RoleStaff, domain.RoleAdmin}
	orderRoles  = []string{domain.RoleDoctor}
	takeRoles   = []string{domain.RoleNurse, domain.RoleStaff, domain.RoleDoctor}
	reportRoles = []string{domain.RoleDoctor}
)

func (s *Service) gate(a authctx.Principal, roles []string) error {
	if !a.HasFacility() {
		return domain.ErrForbidden
	}
	for _, r := range roles {
		if a.Role == r {
			return nil
		}
	}
	return domain.ErrForbidden
}

func (s *Service) rec(ctx context.Context, a authctx.Principal, action, id, patientID string, meta map[string]any) error {
	e := audit.Entry{FacilityID: a.FacilityID, ActorID: a.UserID, ActorRole: a.Role, Action: action, Resource: "radiology_order", ResourceID: id, PatientID: patientID, Metadata: meta}
	if err := s.audit.Record(ctx, e); err != nil {
		return fmt.Errorf("audit %s: %w", action, err)
	}
	return nil
}

func (s *Service) actorName(ctx context.Context, a authctx.Principal) (string, error) {
	n, ok, err := s.staff.Name(ctx, a.FacilityID, a.UserID)
	if err != nil {
		return "", fmt.Errorf("actor: %w", err)
	}
	if !ok || n == "" {
		return "", domain.ErrForbidden
	}
	return n, nil
}

func actorOf(a authctx.Principal) domain.Actor {
	return domain.Actor{UserID: a.UserID, FacilityID: a.FacilityID, Role: a.Role}
}

// ExamTypes is GET /radiology/exam-types.
func (s *Service) ExamTypes(_ context.Context, a authctx.Principal) ([]domain.Exam, error) {
	if err := s.gate(a, readRoles); err != nil {
		return nil, err
	}
	return domain.Exams, nil
}

// OrderInput is POST /radiology/orders.
type OrderInput struct {
	AdmissionID, PatientID, PatientName string
	ExamCode, Reason                    string
	ScheduledAt                         *time.Time
	Pregnant                            bool
	PregnancyOverride                   string
}

// Create is POST /radiology/orders.
func (s *Service) Create(ctx context.Context, a authctx.Principal, in OrderInput) (domain.Order, error) {
	if err := s.gate(a, orderRoles); err != nil {
		return domain.Order{}, err
	}
	exam, ok := domain.ExamByCode(in.ExamCode)
	if !ok {
		return domain.Order{}, domain.ErrExamNotFound
	}
	in.Reason, in.PatientName, in.PregnancyOverride = strings.TrimSpace(in.Reason), strings.TrimSpace(in.PatientName), strings.TrimSpace(in.PregnancyOverride)
	if in.AdmissionID == "" && in.PatientID == "" && in.PatientName == "" {
		return domain.Order{}, domain.ErrPatientRequired
	}
	f := map[string]string{}
	if n := len([]rune(in.Reason)); n < domain.MinReason || n > domain.MaxText {
		f["reason"] = "3-2000 karakter, agar radiolog dapat membandingkan"
	}
	if len(in.PatientName) > 120 {
		f["patient_name"] = "terlalu panjang"
	}
	if len(in.PregnancyOverride) > 300 {
		f["pregnancy_override"] = "terlalu panjang"
	}
	if len(f) > 0 {
		return domain.Order{}, &domain.ValidationError{Fields: f}
	}
	if in.Pregnant && exam.Modality == domain.Xray && len([]rune(in.PregnancyOverride)) < domain.MinOverride {
		return domain.Order{}, domain.ErrPregnancyOverride
	}
	by, err := s.actorName(ctx, a)
	if err != nil {
		return domain.Order{}, err
	}
	n := domain.NewOrder{Exam: exam, Reason: in.Reason, OrderedByID: a.UserID, OrderedBy: by, OrderedAt: s.now(), ScheduledAt: in.ScheduledAt, Pregnant: in.Pregnant, PatientName: in.PatientName}
	if in.Pregnant && exam.Modality == domain.Xray {
		n.PregnancyOverride = in.PregnancyOverride
	}
	n.Status = domain.StatusOrdered
	if in.ScheduledAt != nil && in.ScheduledAt.After(n.OrderedAt) {
		n.Status = domain.StatusScheduled
	}
	switch {
	case in.AdmissionID != "":
		if !uuidRe.MatchString(in.AdmissionID) {
			return domain.Order{}, domain.ErrAdmissionNotFound
		}
		st, err := s.stays.Stay(ctx, a.FacilityID, in.AdmissionID)
		if err != nil {
			return domain.Order{}, err
		}
		if !st.Active {
			return domain.Order{}, domain.ErrNotAdmitted
		}
		n.AdmissionID, n.PatientID, n.PatientName, n.Bed = st.ID, st.PatientID, st.Name, st.Bed
	case in.PatientID != "":
		if s.patients == nil || !uuidRe.MatchString(in.PatientID) {
			return domain.Order{}, domain.ErrPatientNotFound
		}
		name, err := s.patients.Name(ctx, actorOf(a), in.PatientID)
		if err != nil {
			return domain.Order{}, err
		}
		n.PatientID, n.PatientName = in.PatientID, name
	}
	o, err := s.store.Create(ctx, a.FacilityID, n)
	if err != nil {
		return domain.Order{}, err
	}
	return o, s.rec(ctx, a, "radiology.order", o.ID, o.PatientID, map[string]any{"exam": o.ExamCode, "status": o.Status})
}

// ListResult is GET /radiology/orders.
type ListResult struct {
	Data    []domain.Order
	Next    string
	Summary domain.Summary
}

// List is GET /radiology/orders.
func (s *Service) List(ctx context.Context, a authctx.Principal, f domain.Filter) (ListResult, error) {
	if err := s.gate(a, readRoles); err != nil {
		return ListResult{}, err
	}
	if f.Limit <= 0 {
		f.Limit = 50
	}
	if f.Limit > 100 {
		f.Limit = 100
	}
	if f.AdmissionID != "" && !uuidRe.MatchString(f.AdmissionID) {
		return ListResult{Data: []domain.Order{}, Summary: domain.Summary{}}, nil
	}
	list, next, err := s.store.List(ctx, a.FacilityID, f, s.loc)
	if err != nil {
		return ListResult{}, err
	}
	sum, err := s.store.Summary(ctx, a.FacilityID, s.now(), s.loc)
	if err != nil {
		return ListResult{}, err
	}
	return ListResult{Data: list, Next: next, Summary: sum}, s.rec(ctx, a, "radiology.list", "", "", map[string]any{"count": len(list)})
}

func (s *Service) load(ctx context.Context, a authctx.Principal, roles []string, id string) (domain.Order, error) {
	if err := s.gate(a, roles); err != nil {
		return domain.Order{}, err
	}
	if !uuidRe.MatchString(id) {
		return domain.Order{}, domain.ErrOrderNotFound
	}
	return s.store.Get(ctx, a.FacilityID, id)
}

// Take is POST /radiology/orders/{id}/take. The exam is billed to an active stay before it is marked taken: a paid bill stops it.
func (s *Service) Take(ctx context.Context, a authctx.Principal, id string) (domain.Order, error) {
	cur, err := s.load(ctx, a, takeRoles, id)
	if err != nil {
		return domain.Order{}, err
	}
	if cur.Status != domain.StatusOrdered && cur.Status != domain.StatusScheduled {
		return domain.Order{}, domain.ErrAlreadyTaken
	}
	by, err := s.actorName(ctx, a)
	if err != nil {
		return domain.Order{}, err
	}
	billed := false
	if cur.AdmissionID != "" {
		if st, err := s.stays.Stay(ctx, a.FacilityID, cur.AdmissionID); err == nil && st.Active {
			exam, _ := domain.ExamByCode(cur.ExamCode)
			// The source id makes a retry (or a lost race) add the line once.
			err := s.stays.Charge(ctx, actorOf(a), cur.AdmissionID, domain.Charge{Label: cur.Exam, Amount: exam.Price, Kind: "lab", SourceID: "radiology:" + cur.ID})
			if err != nil {
				return domain.Order{}, err
			}
			billed = true
		}
	}
	o, err := s.store.Take(ctx, a.FacilityID, id, s.now())
	if err != nil {
		return domain.Order{}, err
	}
	if billed {
		if err := s.stays.Note(ctx, a.FacilityID, cur.AdmissionID, by, cur.Exam+" taken."); err != nil && !errors.Is(err, domain.ErrNotAdmitted) {
			slog.Error("radiology chart note", "order_id", o.ID, "error", err)
		}
	}
	return o, s.rec(ctx, a, "radiology.take", o.ID, o.PatientID, map[string]any{"billed": billed})
}

// Resend is POST /radiology/orders/{id}/resend.
func (s *Service) Resend(ctx context.Context, a authctx.Principal, id string) (domain.Order, error) {
	if _, err := s.load(ctx, a, takeRoles, id); err != nil {
		return domain.Order{}, err
	}
	o, err := s.store.Resend(ctx, a.FacilityID, id, s.now())
	if err != nil {
		return domain.Order{}, err
	}
	return o, s.rec(ctx, a, "radiology.resend", o.ID, o.PatientID, nil)
}

// ReportInput is POST /radiology/orders/{id}/report.
type ReportInput struct {
	Text     string
	Critical bool
	PhonedTo string
}

// Report is POST /radiology/orders/{id}/report. The text is medical data: it is stored and audited by id, never logged.
func (s *Service) Report(ctx context.Context, a authctx.Principal, id string, in ReportInput) (domain.Order, error) {
	cur, err := s.load(ctx, a, reportRoles, id)
	if err != nil {
		return domain.Order{}, err
	}
	in.Text, in.PhonedTo = strings.TrimSpace(in.Text), strings.TrimSpace(in.PhonedTo)
	switch {
	case cur.Status == domain.StatusReported:
		return domain.Order{}, domain.ErrAlreadyReported
	case cur.Status != domain.StatusWaiting:
		return domain.Order{}, domain.ErrImageNotTaken
	case len([]rune(in.Text)) < domain.MinReport:
		return domain.Order{}, domain.ErrReportTooShort
	case len(in.Text) > 10000 || len(in.PhonedTo) > 120:
		return domain.Order{}, &domain.ValidationError{Fields: map[string]string{"text": "terlalu panjang"}}
	case in.Critical && len([]rune(in.PhonedTo)) < domain.MinPhoned:
		return domain.Order{}, domain.ErrCriticalPhone
	}
	by, err := s.actorName(ctx, a)
	if err != nil {
		return domain.Order{}, err
	}
	if !in.Critical {
		in.PhonedTo = ""
	}
	o, err := s.store.Report(ctx, a.FacilityID, id, domain.Report{Text: in.Text, By: by, At: s.now(), Critical: in.Critical, PhonedTo: in.PhonedTo})
	if err != nil {
		return domain.Order{}, err
	}
	if o.AdmissionID != "" {
		if err := s.stays.Note(ctx, a.FacilityID, o.AdmissionID, by, domain.ChartLine(o.Exam, in.Text, in.Critical)); err != nil && !errors.Is(err, domain.ErrNotAdmitted) {
			slog.Error("radiology chart note", "order_id", o.ID, "error", err)
		}
	}
	return o, s.rec(ctx, a, "radiology.report", o.ID, o.PatientID, map[string]any{"critical": in.Critical})
}
