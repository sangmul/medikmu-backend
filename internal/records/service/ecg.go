package service

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/records/domain"
)

// ECG: doctors only (any doctor of the facility may record, read, correct the interpretation and review), scoped to the
// caller's facility, audited with ids only (never measures or interpretation text). The optional device printout is a
// file of the files module; the records module keeps its id and hands out short-lived signed URLs.

// ecgFilePurpose is the files module purpose a device printout is uploaded with (PDF, PNG or JPEG, audited downloads).
const ecgFilePurpose = "medical_document"

// WithEcgFiles supplies the files module's port for ECG device files. Without it a recording cannot name a file.
func WithEcgFiles(f domain.EcgFiles) Option { return func(s *Service) { s.ecgFiles = f } }

// EcgView is a recording with a short-lived signed URL of its device file ("" without one).
type EcgView struct {
	domain.Ecg
	SourceFileURL string
}

func (s *Service) ecgAccess(who authctx.Principal) error {
	if !who.HasFacility() || !domain.CanUseEcg(who.Role) {
		return domain.ErrForbidden
	}
	return nil
}

// ecgView signs the file URL. No store call or transaction is open here.
func (s *Service) ecgView(ctx context.Context, who authctx.Principal, e domain.Ecg) (EcgView, error) {
	v := EcgView{Ecg: e}
	if e.SourceFileID != "" && s.ecgFiles != nil {
		url, _, err := s.ecgFiles.URL(ctx, who.FacilityID, who.UserID, who.Role, e.SourceFileID)
		if err != nil {
			return EcgView{}, fmt.Errorf("sign ecg file: %w", err)
		}
		v.SourceFileURL = url
	}
	return v, nil
}

// CreateEcg saves a recording. A device file must be the doctor's own ready, unattached PDF, PNG or JPEG upload of the
// purpose medical_document; creating the recording claims it, so one file cannot be reused.
func (s *Service) CreateEcg(ctx context.Context, who authctx.Principal, patientID string, in domain.EcgInput) (EcgView, error) {
	if err := s.ecgAccess(who); err != nil {
		return EcgView{}, err
	}
	if err := s.patient(ctx, who, patientID); err != nil {
		return EcgView{}, err
	}
	e, fields := domain.ValidateEcg(in, s.now())
	if fields == nil {
		fields = map[string]string{}
	}
	if in.VisitID != "" && !uuidRe.MatchString(in.VisitID) {
		fields["visit_id"] = "must be a UUID"
	}
	if in.SourceFileID != "" && !uuidRe.MatchString(in.SourceFileID) {
		fields["source_file_id"] = "must be an uploaded PDF, PNG or JPEG"
	}
	if len(fields) > 0 {
		return EcgView{}, invalid(fields)
	}
	if e.SourceFileID != "" && s.ecgFiles == nil {
		return EcgView{}, domain.ErrFilesUnavailable
	}
	if e.VisitID != "" {
		visit, err := s.visit(ctx, who, e.VisitID)
		if err != nil {
			return EcgView{}, err
		}
		if visit.PatientID != patientID {
			return EcgView{}, domain.ErrNotFound
		}
	}
	badFile := invalid(map[string]string{"source_file_id": "must be an uploaded PDF, PNG or JPEG"})
	if e.SourceFileID != "" {
		file, err := s.ecgFiles.Uploaded(ctx, who.UserID, e.SourceFileID)
		if errors.Is(err, domain.ErrNotFound) {
			return EcgView{}, badFile
		}
		if err != nil {
			return EcgView{}, fmt.Errorf("check ecg file: %w", err)
		}
		if file.Purpose != ecgFilePurpose || !slices.Contains(ecgFileTypes, mediaType(file.ContentType)) {
			return EcgView{}, badFile
		}
	}
	e.PatientID = patientID

	// Insert first, then claim the file, and never hold anything open in between: if somebody claimed the file in the
	// meantime, the new row is discarded (nobody has seen it).
	saved, err := s.store.CreateEcg(ctx, who.FacilityID, e, who.UserID, s.now())
	if err != nil {
		return EcgView{}, err
	}
	if saved.SourceFileID != "" {
		if err := s.ecgFiles.Attach(ctx, who.UserID, saved.SourceFileID, saved.ID); err != nil {
			if derr := s.store.DiscardEcg(ctx, who.FacilityID, saved.ID); derr != nil {
				return EcgView{}, fmt.Errorf("discard ecg after failed attach: %w", derr)
			}
			if errors.Is(err, domain.ErrNotFound) {
				return EcgView{}, badFile
			}
			return EcgView{}, fmt.Errorf("attach ecg file: %w", err)
		}
	}
	if err := s.record(ctx, who, "ecg.create", "ecg", saved.ID, patientID, map[string]any{"visit_id": saved.VisitID, "has_file": saved.SourceFileID != ""}); err != nil {
		return EcgView{}, err
	}
	return s.ecgView(ctx, who, saved)
}

// ecgFileTypes are the media types of a device printout.
var ecgFileTypes = []string{"application/pdf", "image/png", "image/jpeg"}

// EcgPage is a page of recordings, newest first.
type EcgPage struct {
	Rows []EcgView
	Next *domain.Cursor
}

// EcgOfPatient lists a patient's recordings, newest first, and records the access.
func (s *Service) EcgOfPatient(ctx context.Context, who authctx.Principal, patientID string, limit int, cursor *domain.Cursor) (EcgPage, error) {
	if err := s.ecgAccess(who); err != nil {
		return EcgPage{}, err
	}
	if err := s.patient(ctx, who, patientID); err != nil {
		return EcgPage{}, err
	}
	limit, err := pageLimit(limit, domain.DefaultEcgList, domain.MaxEcgList)
	if err != nil {
		return EcgPage{}, err
	}
	rows, err := s.store.ListEcg(ctx, who.FacilityID, patientID, cursor, limit)
	if err != nil {
		return EcgPage{}, err
	}
	var next *domain.Cursor
	if len(rows) > limit {
		rows = rows[:limit]
		next = &domain.Cursor{At: rows[limit-1].RecordedAt, ID: rows[limit-1].ID}
	}
	page := EcgPage{Rows: make([]EcgView, 0, len(rows)), Next: next}
	for _, e := range rows {
		v, err := s.ecgView(ctx, who, e)
		if err != nil {
			return EcgPage{}, err
		}
		page.Rows = append(page.Rows, v)
	}
	if err := s.record(ctx, who, "ecg.read", "ecg", "", patientID, map[string]any{"count": len(page.Rows)}); err != nil {
		return EcgPage{}, err
	}
	return page, nil
}

// GetEcg returns one recording of the caller's facility and records the access.
func (s *Service) GetEcg(ctx context.Context, who authctx.Principal, id string) (EcgView, error) {
	if err := s.ecgAccess(who); err != nil {
		return EcgView{}, err
	}
	e, err := s.store.GetEcg(ctx, who.FacilityID, id)
	if err != nil {
		return EcgView{}, err
	}
	v, err := s.ecgView(ctx, who, e)
	if err != nil {
		return EcgView{}, err
	}
	if err := s.record(ctx, who, "ecg.read", "ecg", e.ID, e.PatientID, nil); err != nil {
		return EcgView{}, err
	}
	return v, nil
}

// UpdateEcg replaces the interpretation. It stays possible after the review (the flag is kept); every change is audited.
func (s *Service) UpdateEcg(ctx context.Context, who authctx.Principal, id string, interpretation *string) (EcgView, error) {
	if err := s.ecgAccess(who); err != nil {
		return EcgView{}, err
	}
	if !uuidRe.MatchString(id) {
		return EcgView{}, domain.ErrNotFound
	}
	if _, err := s.store.GetEcg(ctx, who.FacilityID, id); err != nil {
		return EcgView{}, err
	}
	if interpretation == nil {
		return EcgView{}, invalid(map[string]string{"interpretation": "is required"})
	}
	text, fields := domain.ValidateInterpretation(*interpretation)
	if fields != nil {
		return EcgView{}, invalid(fields)
	}
	e, err := s.store.UpdateEcgInterpretation(ctx, who.FacilityID, id, text)
	if err != nil {
		return EcgView{}, err
	}
	if err := s.record(ctx, who, "ecg.update", "ecg", e.ID, e.PatientID, map[string]any{"reviewed": e.Reviewed()}); err != nil {
		return EcgView{}, err
	}
	return s.ecgView(ctx, who, e)
}

// ReviewEcg marks a recording reviewed by the caller. It happens once: a second review is ErrAlreadyReviewed.
func (s *Service) ReviewEcg(ctx context.Context, who authctx.Principal, id string) (EcgView, error) {
	if err := s.ecgAccess(who); err != nil {
		return EcgView{}, err
	}
	if !uuidRe.MatchString(id) {
		return EcgView{}, domain.ErrNotFound
	}
	e, err := s.store.ReviewEcg(ctx, who.FacilityID, id, who.UserID, s.now())
	if err != nil {
		return EcgView{}, err
	}
	if err := s.record(ctx, who, "ecg.review", "ecg", e.ID, e.PatientID, nil); err != nil {
		return EcgView{}, err
	}
	return s.ecgView(ctx, who, e)
}

// CanReadEcgFile tells the files module whether the caller may download the file attached to the recording: a doctor of
// the recording's facility. It does not audit (the files module audits the download).
func (s *Service) CanReadEcgFile(ctx context.Context, who authctx.Principal, ecgID string) (bool, error) {
	if s.ecgAccess(who) != nil || !uuidRe.MatchString(ecgID) {
		return false, nil
	}
	if _, err := s.store.GetEcg(ctx, who.FacilityID, ecgID); err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}
