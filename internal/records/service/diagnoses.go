package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/records/domain"
)

// DiagnosisInput is a new diagnosis as submitted. Code may be empty (a working diagnosis without ICD-10).
type DiagnosisInput struct {
	VisitID string
	Code    string
	Title   string
	Kind    string // default secondary
	Status  string // default active
	Note    string
	Since   string // default today
}

// CreateDiagnosis adds a diagnosis to a patient's chart. A non-empty code must be well formed and in the catalog.
func (s *Service) CreateDiagnosis(ctx context.Context, who authctx.Principal, patientID string, in DiagnosisInput) (domain.Diagnosis, error) {
	if !who.HasFacility() || !domain.CanWriteDiagnoses(who.Role) {
		return domain.Diagnosis{}, domain.ErrForbidden
	}
	if err := s.patient(ctx, who, patientID); err != nil {
		return domain.Diagnosis{}, err
	}
	var visitID string
	if in.VisitID != "" {
		v, err := s.visit(ctx, who, in.VisitID)
		if err != nil {
			return domain.Diagnosis{}, err
		}
		if v.PatientID != patientID {
			return domain.Diagnosis{}, domain.ErrNotFound // another patient's visit
		}
		visitID = v.ID
	}
	today, err := s.visits.LocalDate(ctx, who.FacilityID, s.now())
	if err != nil {
		return domain.Diagnosis{}, fmt.Errorf("local date: %w", err)
	}
	d := domain.Diagnosis{
		PatientID: patientID, VisitID: visitID, Code: domain.NormalizeCode(in.Code), Title: strings.TrimSpace(in.Title),
		Kind: in.Kind, Status: in.Status, Note: strings.TrimSpace(in.Note), Since: in.Since, AddedBy: domain.Person{ID: who.UserID},
	}
	if d.Kind == "" {
		d.Kind = domain.KindSecondary
	}
	if d.Status == "" {
		d.Status = domain.StatusActive
	}
	if d.Since == "" {
		d.Since = today
	}
	fields := map[string]string{}
	checkText(&d, fields)
	if !domain.ValidKind(d.Kind) {
		fields["kind"] = "must be primary or secondary"
	}
	if !domain.ValidStatus(d.Status) {
		fields["status"] = "must be active, workup or resolved"
	}
	switch {
	case !validDate(d.Since):
		fields["since"] = "format YYYY-MM-DD"
	case d.Since > today:
		fields["since"] = "cannot be in the future"
	}
	if d.Status == domain.StatusResolved {
		d.ResolvedOn = today
	}
	if len(fields) > 0 {
		return domain.Diagnosis{}, invalid(fields)
	}
	if err := s.checkCatalog(ctx, d.Code); err != nil {
		return domain.Diagnosis{}, err
	}
	created, err := s.store.CreateDiagnosis(ctx, who.FacilityID, d)
	if err != nil {
		return domain.Diagnosis{}, err
	}
	if err := s.diagnosisAudit(ctx, who, "diagnosis.create", created); err != nil {
		return domain.Diagnosis{}, err
	}
	return created, nil
}

// checkText validates the title, note and code shape of d (the code is already normalized).
func checkText(d *domain.Diagnosis, fields map[string]string) {
	switch {
	case d.Title == "":
		fields["title"] = "required"
	case utf8.RuneCountInString(d.Title) > domain.MaxTitleRunes:
		fields["title"] = fmt.Sprintf("at most %d characters", domain.MaxTitleRunes)
	}
	if utf8.RuneCountInString(d.Note) > domain.MaxNoteRunes {
		fields["note"] = fmt.Sprintf("at most %d characters", domain.MaxNoteRunes)
	}
	if d.Code != "" && !domain.ValidCode(d.Code) {
		fields["code"] = "not a valid ICD-10 code"
	}
}

// checkCatalog reports ErrUnknownIcd10 for a well formed code that the catalog does not know ("" is fine).
func (s *Service) checkCatalog(ctx context.Context, code string) error {
	if code == "" {
		return nil
	}
	if _, err := s.store.GetIcd10(ctx, code); err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return domain.ErrUnknownIcd10
		}
		return err
	}
	return nil
}

func (s *Service) diagnosisAudit(ctx context.Context, who authctx.Principal, action string, d domain.Diagnosis) error {
	meta := map[string]any{}
	if d.VisitID != "" {
		meta["visit_id"] = d.VisitID
	}
	return s.record(ctx, who, action, "diagnosis", d.ID, d.PatientID, meta)
}

// DiagnosisQuery filters ListDiagnoses.
type DiagnosisQuery struct {
	Statuses       []string
	VisitID        string
	IncludeRemoved bool
	Limit          int
	Cursor         *domain.Cursor
}

// DiagnosisPage is a page of diagnoses, newest first.
type DiagnosisPage struct {
	Rows []domain.Diagnosis
	Next *domain.Cursor
}

// ListDiagnoses returns a patient's diagnoses, newest first, hiding removed ones unless asked, and records the access.
func (s *Service) ListDiagnoses(ctx context.Context, who authctx.Principal, patientID string, q DiagnosisQuery) (DiagnosisPage, error) {
	if !who.HasFacility() || !domain.CanReadDiagnoses(who.Role) {
		return DiagnosisPage{}, domain.ErrForbidden
	}
	if err := s.patient(ctx, who, patientID); err != nil {
		return DiagnosisPage{}, err
	}
	fields := map[string]string{}
	for _, st := range q.Statuses {
		if !domain.ValidStatus(st) {
			fields["status"] = "unknown status " + st
		}
	}
	if q.VisitID != "" && !uuidRe.MatchString(q.VisitID) {
		fields["visit_id"] = "must be a UUID"
	}
	limit, lerr := pageLimit(q.Limit, domain.DefaultDiagnosesLimit, domain.MaxDiagnosesLimit)
	if lerr != nil {
		fields["limit"] = fmt.Sprintf("must be between 1 and %d", domain.MaxDiagnosesLimit)
	}
	if len(fields) > 0 {
		return DiagnosisPage{}, invalid(fields)
	}
	rows, err := s.store.ListDiagnoses(ctx, who.FacilityID, patientID, domain.DiagnosisFilter{
		Statuses: q.Statuses, VisitID: q.VisitID, IncludeRemoved: q.IncludeRemoved, Cursor: q.Cursor, Limit: limit})
	if err != nil {
		return DiagnosisPage{}, err
	}
	page := DiagnosisPage{Rows: rows}
	if len(rows) > limit {
		page.Rows = rows[:limit]
		last := rows[limit-1]
		page.Next = &domain.Cursor{At: last.CreatedAt, ID: last.ID}
	}
	meta := map[string]any{"include_removed": q.IncludeRemoved}
	if err := s.record(ctx, who, "diagnosis.read", "diagnosis", "", patientID, meta); err != nil {
		return DiagnosisPage{}, err
	}
	return page, nil
}

// DiagnosisPatch lists the fields to change; nil fields stay as they are. A non-nil empty Code removes the code.
type DiagnosisPatch struct {
	Code       *string
	Title      *string
	Kind       *string
	Status     *string
	ResolvedOn *string
	Note       *string
}

// UpdateDiagnosis changes a diagnosis that is not removed. Concurrent edits of one diagnosis are last write wins.
func (s *Service) UpdateDiagnosis(ctx context.Context, who authctx.Principal, id string, p DiagnosisPatch) (domain.Diagnosis, error) {
	if !who.HasFacility() || !domain.CanWriteDiagnoses(who.Role) {
		return domain.Diagnosis{}, domain.ErrForbidden
	}
	if !uuidRe.MatchString(id) {
		return domain.Diagnosis{}, domain.ErrNotFound
	}
	if p == (DiagnosisPatch{}) {
		return domain.Diagnosis{}, invalid(map[string]string{"body": "nothing to change"})
	}
	d, err := s.store.GetDiagnosis(ctx, who.FacilityID, id)
	if err != nil {
		return domain.Diagnosis{}, err
	}
	today, err := s.visits.LocalDate(ctx, who.FacilityID, s.now())
	if err != nil {
		return domain.Diagnosis{}, fmt.Errorf("local date: %w", err)
	}
	wasResolved := d.Status == domain.StatusResolved
	if p.Code != nil {
		d.Code = domain.NormalizeCode(*p.Code)
	}
	if p.Title != nil {
		d.Title = strings.TrimSpace(*p.Title)
	}
	if p.Kind != nil {
		d.Kind = *p.Kind
	}
	if p.Status != nil {
		d.Status = *p.Status
	}
	if p.Note != nil {
		d.Note = strings.TrimSpace(*p.Note)
	}
	fields := map[string]string{}
	checkText(&d, fields)
	if !domain.ValidKind(d.Kind) {
		fields["kind"] = "must be primary or secondary"
	}
	if !domain.ValidStatus(d.Status) {
		fields["status"] = "must be active, workup or resolved"
	}
	switch {
	case d.Status != domain.StatusResolved:
		if p.ResolvedOn != nil {
			fields["resolved_on"] = "only a resolved diagnosis has a resolution date"
		}
		d.ResolvedOn = ""
	case p.ResolvedOn != nil:
		d.ResolvedOn = *p.ResolvedOn
	case !wasResolved || d.ResolvedOn == "":
		d.ResolvedOn = today
	}
	if d.ResolvedOn != "" {
		switch {
		case !validDate(d.ResolvedOn):
			fields["resolved_on"] = "format YYYY-MM-DD"
		case d.ResolvedOn < d.Since:
			fields["resolved_on"] = "cannot be before the start date"
		case d.ResolvedOn > today:
			fields["resolved_on"] = "cannot be in the future"
		}
	}
	if len(fields) > 0 {
		return domain.Diagnosis{}, invalid(fields)
	}
	if p.Code != nil {
		if err := s.checkCatalog(ctx, d.Code); err != nil {
			return domain.Diagnosis{}, err
		}
	}
	saved, err := s.store.SaveDiagnosis(ctx, who.FacilityID, d)
	if err != nil {
		return domain.Diagnosis{}, err
	}
	if err := s.diagnosisAudit(ctx, who, "diagnosis.update", saved); err != nil {
		return domain.Diagnosis{}, err
	}
	return saved, nil
}

// RemoveDiagnosis soft-removes a diagnosis: it keeps who removed it and why, and leaves lists unless asked for.
func (s *Service) RemoveDiagnosis(ctx context.Context, who authctx.Principal, id, reason string) error {
	if !who.HasFacility() || !domain.CanWriteDiagnoses(who.Role) {
		return domain.ErrForbidden
	}
	if !uuidRe.MatchString(id) {
		return domain.ErrNotFound
	}
	reason = strings.TrimSpace(reason)
	if utf8.RuneCountInString(reason) > domain.MaxReasonRunes {
		return invalid(map[string]string{"reason": fmt.Sprintf("at most %d characters", domain.MaxReasonRunes)})
	}
	d, err := s.store.RemoveDiagnosis(ctx, who.FacilityID, id, who.UserID, reason, s.now())
	if err != nil {
		return err
	}
	return s.diagnosisAudit(ctx, who, "diagnosis.remove", d)
}

// VisitDiagnoses lists the diagnoses of one visit for another module (billing's claim check). It neither authorizes nor audits:
// the calling module has authorized the caller and audits its own read.
func (s *Service) VisitDiagnoses(ctx context.Context, facilityID, patientID, visitID string) ([]domain.Diagnosis, error) {
	return s.store.ListDiagnoses(ctx, facilityID, patientID, domain.DiagnosisFilter{VisitID: visitID, Limit: domain.MaxDiagnosesLimit})
}
