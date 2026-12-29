package service

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/records/domain"
)

// Specialty data: doctors only (any kind, whatever the doctor's specialty), append-only, scoped to the caller's facility,
// audited with ids and the kind only (never the scores, findings or plans inside `data`).

// SpecialtyInput appends an entry. Data is the raw JSON object whose shape depends on Kind.
type SpecialtyInput struct {
	Kind    string
	VisitID string
	Data    json.RawMessage
}

func (s *Service) specialtyAccess(who authctx.Principal) error {
	if !who.HasFacility() || !domain.CanUseSpecialty(who.Role) {
		return domain.ErrForbidden
	}
	return nil
}

// CreateSpecialty validates data against the schema of the kind and appends the entry.
func (s *Service) CreateSpecialty(ctx context.Context, who authctx.Principal, patientID string, in SpecialtyInput) (domain.SpecialtyEntry, error) {
	if err := s.specialtyAccess(who); err != nil {
		return domain.SpecialtyEntry{}, err
	}
	if err := s.patient(ctx, who, patientID); err != nil {
		return domain.SpecialtyEntry{}, err
	}
	data, fields := domain.ValidateSpecialty(in.Kind, in.Data)
	if fields == nil {
		fields = map[string]string{}
	}
	if in.VisitID != "" && !uuidRe.MatchString(in.VisitID) {
		fields["visit_id"] = "must be a UUID"
	}
	if len(fields) > 0 {
		return domain.SpecialtyEntry{}, invalid(fields)
	}
	if in.VisitID != "" {
		visit, err := s.visit(ctx, who, in.VisitID)
		if err != nil {
			return domain.SpecialtyEntry{}, err
		}
		if visit.PatientID != patientID {
			return domain.SpecialtyEntry{}, domain.ErrNotFound
		}
	}
	e, err := s.store.CreateSpecialty(ctx, who.FacilityID, domain.SpecialtyEntry{
		PatientID: patientID, VisitID: in.VisitID, Kind: in.Kind, Data: data}, who.UserID, s.now())
	if err != nil {
		return domain.SpecialtyEntry{}, err
	}
	if err := s.record(ctx, who, "specialty_data.create", "specialty_data", e.ID, patientID, map[string]any{"kind": e.Kind, "visit_id": e.VisitID}); err != nil {
		return domain.SpecialtyEntry{}, err
	}
	return e, nil
}

// SpecialtyPage is a page of entries, newest first.
type SpecialtyPage struct {
	Rows []domain.SpecialtyEntry
	Next *domain.Cursor
}

// SpecialtyOfPatient lists a patient's entries of one kind, newest first (the first one is the current panel), and
// records the access.
func (s *Service) SpecialtyOfPatient(ctx context.Context, who authctx.Principal, patientID, kind string, limit int, cursor *domain.Cursor) (SpecialtyPage, error) {
	if err := s.specialtyAccess(who); err != nil {
		return SpecialtyPage{}, err
	}
	if err := s.patient(ctx, who, patientID); err != nil {
		return SpecialtyPage{}, err
	}
	fields := map[string]string{}
	switch {
	case kind == "":
		fields["kind"] = "is required"
	case !domain.ValidSpecialtyKind(kind):
		fields["kind"] = "unknown kind"
	}
	limit, lerr := pageLimit(limit, domain.DefaultSpecialtyList, domain.MaxSpecialtyList)
	if lerr != nil {
		fields["limit"] = fmt.Sprintf("must be between 1 and %d", domain.MaxSpecialtyList)
	}
	if len(fields) > 0 {
		return SpecialtyPage{}, invalid(fields)
	}
	rows, err := s.store.ListSpecialty(ctx, who.FacilityID, patientID, domain.SpecialtyFilter{Kind: kind, Cursor: cursor, Limit: limit})
	if err != nil {
		return SpecialtyPage{}, err
	}
	page := SpecialtyPage{Rows: rows}
	if len(rows) > limit {
		page.Rows = rows[:limit]
		page.Next = &domain.Cursor{At: rows[limit-1].CreatedAt, ID: rows[limit-1].ID}
	}
	if err := s.record(ctx, who, "specialty_data.read", "specialty_data", "", patientID, map[string]any{"kind": kind, "count": len(page.Rows)}); err != nil {
		return SpecialtyPage{}, err
	}
	return page, nil
}
