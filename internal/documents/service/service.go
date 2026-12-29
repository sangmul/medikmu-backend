// Package service implements the documents use cases (#42). Authorization is here: staff prepare drafts, only a doctor issues
// (with the signing PIN), a doctor or admin voids and corrects. Reading or changing a letter writes an audit row (ids only).
package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/documents/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/pdf"
)

var (
	uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	// A letter's labels, used for the bill line.
	labels = map[string]string{domain.TypeSickLeave: "Surat keterangan sakit", domain.TypeHealthCert: "Surat keterangan sehat", domain.TypeReferral: "Surat rujukan", domain.TypeControl: "Surat kontrol"}
)

// Label is the Indonesian name of a type.
func Label(t string) string { return labels[t] }

// Service holds the use cases.
type Service struct {
	store     domain.Store
	patients  domain.Patients
	visits    domain.Visits
	signer    domain.Signer
	fees      domain.Fees
	appts     domain.Appointments
	audit     audit.Recorder
	now       func() time.Time
	zone      *time.Location
	identity  pdf.Identity
	verifyURL string
}

// Option customises a Service.
type Option func(*Service)

// WithVisits checks the visit a letter is attached to.
func WithVisits(v domain.Visits) Option { return func(s *Service) { s.visits = v } }

// WithFees bills the letter's fee to the visit's open bill when it is issued.
func WithFees(f domain.Fees) Option { return func(s *Service) { s.fees = f } }

// WithAppointments books the follow-up of a control letter.
func WithAppointments(a domain.Appointments) Option { return func(s *Service) { s.appts = a } }

// WithClock replaces time.Now (tests).
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// New builds a Service.
func New(store domain.Store, patients domain.Patients, signer domain.Signer, rec audit.Recorder, opts ...Option) *Service {
	zone, err := time.LoadLocation("Asia/Jakarta")
	if err != nil {
		zone = time.FixedZone("WIB", 7*3600)
	}
	s := &Service{store: store, patients: patients, signer: signer, audit: rec, now: time.Now, zone: zone}
	for _, o := range opts {
		o(s)
	}
	return s
}

func (s *Service) rec(ctx context.Context, a authctx.Principal, action string, d domain.Document, meta map[string]any) error {
	e := audit.Entry{FacilityID: a.FacilityID, ActorID: a.UserID, ActorRole: a.Role, Action: action, Resource: "document", ResourceID: d.ID, PatientID: d.PatientID, Metadata: meta}
	if err := s.audit.Record(ctx, e); err != nil {
		return fmt.Errorf("audit %s: %w", action, err)
	}
	return nil
}

func (s *Service) today() string { return s.now().In(s.zone).Format(domain.DateLayout) }

// AgeLabel is the age text of a snapshot ("6 yr 2 mo").
func AgeLabel(birth, on time.Time) string {
	if birth.IsZero() || on.Before(birth) {
		return ""
	}
	months := (on.Year()-birth.Year())*12 + int(on.Month()) - int(birth.Month())
	if on.Day() < birth.Day() {
		months--
	}
	switch {
	case months >= 12:
		if months%12 == 0 {
			return fmt.Sprintf("%d yr", months/12)
		}
		return fmt.Sprintf("%d yr %d mo", months/12, months%12)
	case months >= 1:
		return fmt.Sprintf("%d mo", months)
	}
	return fmt.Sprintf("%d d", int(on.Sub(birth).Hours()/24))
}

// CreateInput is POST /documents.
type CreateInput struct {
	Type      string
	PatientID string
	VisitID   string
	Content   json.RawMessage
}

// Create makes a draft. The patient snapshot is built here from the patient record; the client sends none.
func (s *Service) Create(ctx context.Context, a authctx.Principal, in CreateInput) (domain.Document, error) {
	if !a.HasFacility() || !domain.CanPrepare(a.Role) {
		return domain.Document{}, domain.ErrForbidden
	}
	if !domain.ValidType(in.Type) {
		return domain.Document{}, &domain.ValidationError{Fields: map[string]string{"type": "must be sick_leave, health_cert, referral or control"}}
	}
	_, content, err := parseContent(in.Type, in.Content)
	if err != nil {
		return domain.Document{}, err
	}
	if !uuidRe.MatchString(in.PatientID) {
		return domain.Document{}, domain.ErrPatientNotFound
	}
	snap, err := s.patients.Snapshot(ctx, a.FacilityID, a.Role, a.UserID, in.PatientID)
	if err != nil {
		return domain.Document{}, err
	}
	if in.VisitID != "" {
		if err := s.checkVisit(ctx, a.FacilityID, in.VisitID, in.PatientID); err != nil {
			return domain.Document{}, err
		}
	}
	name, _, _ := s.signer.Credentials(ctx, a.UserID) // the author's display name; an empty one is fine
	d, err := s.store.Create(ctx, domain.Document{FacilityID: a.FacilityID, Type: in.Type, PatientID: in.PatientID, Patient: snap, VisitID: in.VisitID, Content: content,
		CreatedBy: domain.Person{ID: a.UserID, Name: name}})
	if err != nil {
		return domain.Document{}, err
	}
	if err := s.rec(ctx, a, "document.create", d, map[string]any{"type": d.Type}); err != nil {
		return domain.Document{}, err
	}
	return d, nil
}

func (s *Service) checkVisit(ctx context.Context, facilityID, visitID, patientID string) error {
	if !uuidRe.MatchString(visitID) || s.visits == nil {
		return domain.ErrVisitNotFound
	}
	v, err := s.visits.Visit(ctx, facilityID, visitID)
	if err != nil {
		return err
	}
	if !strings.EqualFold(v.PatientID, patientID) {
		return domain.ErrVisitNotFound
	}
	return nil
}

func (s *Service) load(ctx context.Context, a authctx.Principal, id string, allow func(string) bool) (domain.Document, error) {
	if !a.HasFacility() || !allow(a.Role) {
		return domain.Document{}, domain.ErrForbidden
	}
	if !uuidRe.MatchString(id) {
		return domain.Document{}, domain.ErrNotFound
	}
	return s.store.Get(ctx, a.FacilityID, id)
}

// Get returns a document; the read is audited.
func (s *Service) Get(ctx context.Context, a authctx.Principal, id string) (domain.Document, error) {
	d, err := s.load(ctx, a, id, domain.CanRead)
	if err != nil {
		return domain.Document{}, err
	}
	if err := s.rec(ctx, a, "document.read", d, nil); err != nil {
		return domain.Document{}, err
	}
	return d, nil
}

// ListInput is GET /documents.
type ListInput struct {
	Status, Type, PatientID, VisitID, Query, From, To string
	Limit                                             int
	Cursor                                            string
}

// Page is a page of the register with its counters.
type Page struct {
	Documents []domain.Document
	Next      string
	Counts    domain.Counts
}

// List returns the register; the read is audited (with the patient filter).
func (s *Service) List(ctx context.Context, a authctx.Principal, in ListInput) (Page, error) {
	if !a.HasFacility() || !domain.CanRead(a.Role) {
		return Page{}, domain.ErrForbidden
	}
	f := map[string]string{}
	if in.Status != "" && in.Status != domain.StatusDraft && in.Status != domain.StatusIssued && in.Status != domain.StatusVoid {
		f["status"] = "must be draft, issued or void"
	}
	if in.Type != "" && !domain.ValidType(in.Type) {
		f["type"] = "unknown type"
	}
	for k, v := range map[string]string{"patient_id": in.PatientID, "visit_id": in.VisitID} {
		if v != "" && !uuidRe.MatchString(v) {
			f[k] = "must be a valid id"
		}
	}
	for k, v := range map[string]string{"from": in.From, "to": in.To} {
		if v != "" && !validDate(v) {
			f[k] = "must be YYYY-MM-DD"
		}
	}
	if in.Limit < 0 || in.Limit > domain.MaxLimit {
		f["limit"] = fmt.Sprintf("must be between 1 and %d", domain.MaxLimit)
	}
	q := strings.TrimSpace(in.Query)
	if utf8.RuneCountInString(q) > 80 {
		f["q"] = "must be at most 80 characters"
	}
	if len(f) > 0 {
		return Page{}, &domain.ValidationError{Fields: f}
	}
	lf := domain.ListFilter{Status: in.Status, Type: in.Type, PatientID: in.PatientID, VisitID: in.VisitID, Query: q, From: in.From, To: in.To, Limit: in.Limit, Cursor: in.Cursor}
	rows, next, err := s.store.List(ctx, a.FacilityID, lf)
	if errors.Is(err, domain.ErrInvalidCursor) {
		return Page{}, &domain.ValidationError{Fields: map[string]string{"cursor": "invalid"}}
	}
	if err != nil {
		return Page{}, err
	}
	counts, err := s.store.Counts(ctx, a.FacilityID, lf)
	if err != nil {
		return Page{}, err
	}
	meta := map[string]any{"count": len(rows)}
	if err := s.audit.Record(ctx, audit.Entry{FacilityID: a.FacilityID, ActorID: a.UserID, ActorRole: a.Role, Action: "document.list", Resource: "document", PatientID: in.PatientID, Metadata: meta}); err != nil {
		return Page{}, fmt.Errorf("audit document.list: %w", err)
	}
	return Page{Documents: rows, Next: next, Counts: counts}, nil
}

func canEdit(a authctx.Principal, d domain.Document) bool {
	return a.Role == domain.RoleDoctor || a.Role == domain.RoleAdmin || d.CreatedBy.ID == a.UserID
}

// Update replaces the content of a draft: its author, a doctor or an admin.
func (s *Service) Update(ctx context.Context, a authctx.Principal, id string, content json.RawMessage) (domain.Document, error) {
	d, err := s.load(ctx, a, id, domain.CanPrepare)
	if err != nil {
		return domain.Document{}, err
	}
	if !canEdit(a, d) {
		return domain.Document{}, domain.ErrForbidden
	}
	if d.Status != domain.StatusDraft {
		return domain.Document{}, domain.ErrLocked
	}
	_, raw, err := parseContent(d.Type, content)
	if err != nil {
		return domain.Document{}, err
	}
	out, err := s.store.UpdateContent(ctx, a.FacilityID, d.ID, raw)
	if err != nil {
		return domain.Document{}, err
	}
	if err := s.rec(ctx, a, "document.update", out, nil); err != nil {
		return domain.Document{}, err
	}
	return out, nil
}

// Delete removes a draft: its author, a doctor or an admin.
func (s *Service) Delete(ctx context.Context, a authctx.Principal, id string) error {
	d, err := s.load(ctx, a, id, domain.CanPrepare)
	if err != nil {
		return err
	}
	if !canEdit(a, d) {
		return domain.ErrForbidden
	}
	if err := s.store.DeleteDraft(ctx, a.FacilityID, d.ID); err != nil {
		return err
	}
	return s.rec(ctx, a, "document.delete", d, nil)
}

// IssueInput is POST /documents/{id}/issue.
type IssueInput struct{ PIN, Token string }

// Issue signs and issues a draft: only a doctor, with the signing PIN. Billing the fee and booking the follow-up happen after the
// letter is issued; their result is reported on the document and a failure there never undoes the letter.
func (s *Service) Issue(ctx context.Context, a authctx.Principal, id string, in IssueInput) (domain.Document, error) {
	if !a.HasFacility() || a.Role != domain.RoleDoctor {
		return domain.Document{}, domain.ErrForbidden
	}
	d, err := s.load(ctx, a, id, func(r string) bool { return r == domain.RoleDoctor })
	if err != nil {
		return domain.Document{}, err
	}
	if d.Status != domain.StatusDraft {
		return domain.Document{}, domain.ErrNotDraft
	}
	v, _, err := parseContent(d.Type, d.Content)
	if err != nil {
		return domain.Document{}, err
	}
	if f := validateForIssue(v, s.today()); len(f) > 0 {
		return domain.Document{}, &domain.ValidationError{Fields: f, Code: "validation_failed"}
	}
	if err := s.signer.Authorize(ctx, a.UserID, in.PIN, in.Token); err != nil {
		return domain.Document{}, err
	}
	name, creds, err := s.signer.Credentials(ctx, a.UserID)
	if err != nil {
		return domain.Document{}, err
	}
	out, err := s.store.Issue(ctx, a.FacilityID, d.ID, domain.IssueData{By: domain.Person{ID: a.UserID, Name: name}, SignedBy: name, Credentials: creds, Now: s.now().UTC(), Zone: s.zone})
	if err != nil {
		return domain.Document{}, err
	}
	if err := s.rec(ctx, a, "document.issue", out, map[string]any{"type": out.Type, "number": out.Number}); err != nil {
		return domain.Document{}, err
	}
	out.Billing = s.bill(ctx, out)
	if c, ok := v.(*control); ok && c.CreateAppointment && s.appts != nil && out.Appointment == "" {
		out.Appointment = s.followUp(ctx, a, out, c)
	}
	return out, nil
}

// bill adds the letter's fee to the visit's open bill and records what happened.
func (s *Service) bill(ctx context.Context, d domain.Document) *domain.Billing {
	skip := func(reason string) *domain.Billing {
		b := &domain.Billing{Status: "skipped", Reason: reason}
		if err := s.store.SetBilling(ctx, d.FacilityID, d.ID, *b); err != nil {
			slog.Error("recording the billing result failed", "document_id", d.ID, "error", err)
		}
		return b
	}
	if s.fees == nil || d.VisitID == "" {
		return skip("no_visit")
	}
	amount, err := s.fees.DocumentFee(ctx, d.FacilityID, d.Type)
	if err != nil {
		slog.Error("reading the document fee failed", "document_id", d.ID, "error", err)
		return nil
	}
	if amount <= 0 {
		return skip("no_fee")
	}
	billID, lineID, reason, err := s.fees.Charge(ctx, d.FacilityID, domain.Charge{VisitID: d.VisitID, Label: labels[d.Type], Ref: d.Number, DocumentID: d.ID, Amount: amount})
	if err != nil {
		slog.Error("billing the document fee failed", "document_id", d.ID, "error", err)
		return nil
	}
	if reason != "" {
		return skip(reason)
	}
	b := &domain.Billing{Status: "billed", BillID: billID, LineID: lineID, Amount: amount}
	if err := s.store.SetBilling(ctx, d.FacilityID, d.ID, *b); err != nil {
		slog.Error("recording the billing result failed", "document_id", d.ID, "error", err)
	}
	return b
}

// followUp books the follow-up visit of a control letter with the signing doctor. A failure is logged and leaves no appointment.
func (s *Service) followUp(ctx context.Context, a authctx.Principal, d domain.Document, c *control) string {
	id, err := s.appts.BookFollowUp(ctx, d.FacilityID, domain.FollowUp{DoctorID: a.UserID, PatientID: d.PatientID, Date: c.Date, Time: c.Time, Reason: c.Reason})
	if err != nil {
		slog.Warn("booking the follow-up failed", "document_id", d.ID, "error", err)
		return ""
	}
	if err := s.store.SetAppointment(ctx, d.FacilityID, d.ID, id); err != nil {
		slog.Error("recording the follow-up failed", "document_id", d.ID, "error", err)
	}
	return id
}

// Void voids an issued document with a reason (doctor, admin). The number stays.
func (s *Service) Void(ctx context.Context, a authctx.Principal, id, reason string) (domain.Document, error) {
	d, err := s.load(ctx, a, id, func(r string) bool { return r == domain.RoleDoctor || r == domain.RoleAdmin })
	if err != nil {
		return domain.Document{}, err
	}
	reason = strings.TrimSpace(reason)
	if n := utf8.RuneCountInString(reason); n < 3 || n > 300 {
		return domain.Document{}, &domain.ValidationError{Fields: map[string]string{"reason": "must be 3-300 characters"}}
	}
	if d.Status != domain.StatusIssued {
		return domain.Document{}, domain.ErrNotIssued
	}
	out, err := s.store.Void(ctx, a.FacilityID, d.ID, a.UserID, reason, s.now().UTC())
	if err != nil {
		return domain.Document{}, err
	}
	if err := s.rec(ctx, a, "document.void", out, map[string]any{"number": out.Number}); err != nil {
		return domain.Document{}, err
	}
	return out, nil
}

// Correct makes a new draft from an issued document; issuing it voids the original in the same transaction.
func (s *Service) Correct(ctx context.Context, a authctx.Principal, id string) (domain.Document, error) {
	d, err := s.load(ctx, a, id, func(r string) bool { return r == domain.RoleDoctor || r == domain.RoleAdmin })
	if err != nil {
		return domain.Document{}, err
	}
	if d.Status != domain.StatusIssued {
		return domain.Document{}, domain.ErrNotIssued
	}
	snap, err := s.patients.Snapshot(ctx, a.FacilityID, a.Role, a.UserID, d.PatientID)
	if err != nil {
		return domain.Document{}, err
	}
	name, _, _ := s.signer.Credentials(ctx, a.UserID)
	out, err := s.store.Create(ctx, domain.Document{FacilityID: a.FacilityID, Type: d.Type, PatientID: d.PatientID, Patient: snap, VisitID: d.VisitID, Content: d.Content,
		CreatedBy: domain.Person{ID: a.UserID, Name: name}, Supersedes: d.ID})
	if err != nil {
		return domain.Document{}, err
	}
	if err := s.rec(ctx, a, "document.correct", out, map[string]any{"supersedes": d.ID}); err != nil {
		return domain.Document{}, err
	}
	return out, nil
}
