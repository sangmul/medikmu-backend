package service

import (
	"context"
	"fmt"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/records/domain"
)

// Odontogram: doctor only, scoped to the caller's facility, audited with ids only (tooth numbers and notes are medical
// data and stay out of the audit log).

// OdontogramInput replaces the chart. BaseRevision is the revision the client loaded (0 for an empty chart).
type OdontogramInput struct {
	BaseRevision int
	VisitID      string
	Teeth        map[string]domain.Tooth
}

// Odontogram returns the current chart of a patient (revision 0 and no teeth when none was saved) and records the access.
func (s *Service) Odontogram(ctx context.Context, who authctx.Principal, patientID string) (domain.Odontogram, error) {
	if err := s.sketchAccess(who); err != nil {
		return domain.Odontogram{}, err
	}
	if err := s.patient(ctx, who, patientID); err != nil {
		return domain.Odontogram{}, err
	}
	o, err := s.store.CurrentOdontogram(ctx, who.FacilityID, patientID)
	if err != nil {
		return domain.Odontogram{}, err
	}
	if err := s.record(ctx, who, "odontogram.read", "odontogram", "", patientID, map[string]any{"revision": o.Revision}); err != nil {
		return domain.Odontogram{}, err
	}
	return o, nil
}

// SaveOdontogram appends a revision with the whole chart ("Save chart"). Healthy teeth are dropped. A stale base
// revision is a *domain.RevisionConflictError; so is losing a race against another save of the same base.
func (s *Service) SaveOdontogram(ctx context.Context, who authctx.Principal, patientID string, in OdontogramInput) (domain.Odontogram, error) {
	if err := s.sketchAccess(who); err != nil {
		return domain.Odontogram{}, err
	}
	if err := s.patient(ctx, who, patientID); err != nil {
		return domain.Odontogram{}, err
	}
	fields := domain.ValidateTeeth(in.Teeth)
	if in.BaseRevision < 0 {
		if fields == nil {
			fields = map[string]string{}
		}
		fields["base_revision"] = "must be 0 or more"
	}
	if in.VisitID != "" && !uuidRe.MatchString(in.VisitID) {
		if fields == nil {
			fields = map[string]string{}
		}
		fields["visit_id"] = "must be a UUID"
	}
	if fields != nil {
		return domain.Odontogram{}, invalid(fields)
	}
	if in.VisitID != "" {
		visit, err := s.visit(ctx, who, in.VisitID)
		if err != nil {
			return domain.Odontogram{}, err
		}
		if visit.PatientID != patientID {
			return domain.Odontogram{}, domain.ErrNotFound
		}
	}
	cur, err := s.store.CurrentOdontogram(ctx, who.FacilityID, patientID)
	if err != nil {
		return domain.Odontogram{}, err
	}
	if cur.Revision != in.BaseRevision {
		return domain.Odontogram{}, &domain.RevisionConflictError{Current: cur.Revision}
	}
	teeth := domain.Normalize(in.Teeth)
	saved, err := s.store.SaveOdontogram(ctx, who.FacilityID, domain.OdontogramSave{
		PatientID: patientID, BaseRevision: in.BaseRevision, VisitID: in.VisitID, Teeth: teeth,
		Changed: domain.ChangedTeeth(cur.Teeth, teeth), ActorID: who.UserID, At: s.now()})
	if err != nil {
		return domain.Odontogram{}, err
	}
	meta := map[string]any{"revision": saved.Revision, "visit_id": in.VisitID}
	if err := s.record(ctx, who, "odontogram.update", "odontogram", "", patientID, meta); err != nil {
		return domain.Odontogram{}, err
	}
	return saved, nil
}

// OdontogramPage is a page of the revision history, newest first.
type OdontogramPage struct {
	Rows []domain.OdontogramRevision
	Next *domain.Cursor
}

// OdontogramRevisions lists the saved states of the chart, newest first, and records the access.
func (s *Service) OdontogramRevisions(ctx context.Context, who authctx.Principal, patientID string, limit int, cursor *domain.Cursor) (OdontogramPage, error) {
	if err := s.sketchAccess(who); err != nil {
		return OdontogramPage{}, err
	}
	if err := s.patient(ctx, who, patientID); err != nil {
		return OdontogramPage{}, err
	}
	n, err := pageLimit(limit, domain.DefaultRevisions, domain.MaxRevisions)
	if err != nil {
		return OdontogramPage{}, invalid(map[string]string{"limit": fmt.Sprintf("must be between 1 and %d", domain.MaxRevisions)})
	}
	rows, err := s.store.ListOdontogramRevisions(ctx, who.FacilityID, patientID, cursor, n)
	if err != nil {
		return OdontogramPage{}, err
	}
	page := OdontogramPage{Rows: rows}
	if len(rows) > n {
		page.Rows = rows[:n]
		page.Next = &domain.Cursor{At: rows[n-1].SavedAt, ID: rows[n-1].ID}
	}
	if err := s.record(ctx, who, "odontogram.read", "odontogram", "", patientID, map[string]any{"history": true}); err != nil {
		return OdontogramPage{}, err
	}
	return page, nil
}
