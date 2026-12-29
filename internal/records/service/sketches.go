package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/records/domain"
)

// Sketches: doctor only (removal is also open to the facility admin), scoped to the caller's facility, audited with ids
// only. The image is a file of the files module; the records module keeps its id and hands out short-lived signed URLs.

// sketchFilePurpose is the files module purpose the image must have been uploaded with.
const sketchFilePurpose = "sketch"

// WithSketchFiles supplies the files module's port. Without it sketches cannot be created or shown.
func WithSketchFiles(f domain.SketchFiles) Option { return func(s *Service) { s.files = f } }

// SketchInput creates a sketch. VisitID and RecordID are optional: a draft sketch has neither.
type SketchInput struct {
	VisitID     string
	RecordID    string
	TemplateID  string
	Title       string
	ImageFileID string
	Width       int
	Height      int
	Pins        []domain.Pin
}

// SketchView is a sketch with a short-lived signed URL of its image.
type SketchView struct {
	domain.Sketch
	ImageURL          string
	ImageURLExpiresAt time.Time
}

func (s *Service) sketchAccess(who authctx.Principal) error {
	if !who.HasFacility() || !domain.CanUseSketches(who.Role) {
		return domain.ErrForbidden
	}
	return nil
}

// CreateSketch saves a drawing whose image the doctor uploaded first. The image must be the doctor's own ready, unattached
// PNG or JPEG of at most 2 MB; creating the sketch claims it, so one image cannot be reused.
func (s *Service) CreateSketch(ctx context.Context, who authctx.Principal, patientID string, in SketchInput) (SketchView, error) {
	if err := s.sketchAccess(who); err != nil {
		return SketchView{}, err
	}
	if s.files == nil {
		return SketchView{}, domain.ErrFilesUnavailable
	}
	if err := s.patient(ctx, who, patientID); err != nil {
		return SketchView{}, err
	}
	fields := map[string]string{}
	if !domain.ValidSketchTemplate(in.TemplateID) {
		fields["template_id"] = "unknown template"
	}
	if !domain.ValidSketchTitle(in.Title) {
		fields["title"] = fmt.Sprintf("must be 1 to %d characters", domain.MaxTitleRunes)
	}
	if in.Width < 1 || in.Width > domain.MaxSketchSide {
		fields["width"] = fmt.Sprintf("must be between 1 and %d", domain.MaxSketchSide)
	}
	if in.Height < 1 || in.Height > domain.MaxSketchSide {
		fields["height"] = fmt.Sprintf("must be between 1 and %d", domain.MaxSketchSide)
	}
	if fields["width"] == "" && fields["height"] == "" {
		for k, v := range domain.ValidatePins(in.Pins, in.Width, in.Height) {
			fields[k] = v
		}
	}
	if in.VisitID != "" && !uuidRe.MatchString(in.VisitID) {
		fields["visit_id"] = "must be a UUID"
	}
	if in.RecordID != "" && !uuidRe.MatchString(in.RecordID) {
		fields["record_id"] = "must be a UUID"
	}
	if !uuidRe.MatchString(in.ImageFileID) {
		fields["image_file_id"] = "must be a PNG or JPEG up to 2 MB"
	}
	if len(fields) > 0 {
		return SketchView{}, invalid(fields)
	}

	visitID := in.VisitID
	if visitID != "" {
		visit, err := s.visit(ctx, who, visitID)
		if err != nil {
			return SketchView{}, err
		}
		if visit.PatientID != patientID {
			return SketchView{}, domain.ErrNotFound
		}
	}
	if in.RecordID != "" {
		rec, err := s.store.GetRecord(ctx, who.FacilityID, in.RecordID)
		if err != nil {
			return SketchView{}, err
		}
		if rec.PatientID != patientID {
			return SketchView{}, domain.ErrNotFound
		}
		if rec.Signed() {
			return SketchView{}, domain.ErrRecordSigned
		}
		switch {
		case visitID == "":
			visitID = rec.VisitID // a sketch of a note belongs to the note's visit
		case rec.VisitID != visitID:
			return SketchView{}, invalid(map[string]string{"record_id": "does not belong to the visit"})
		}
	}

	badImage := invalid(map[string]string{"image_file_id": "must be a PNG or JPEG up to 2 MB"})
	file, err := s.files.Uploaded(ctx, who.UserID, in.ImageFileID)
	if errors.Is(err, domain.ErrNotFound) {
		return SketchView{}, badImage
	}
	if err != nil {
		return SketchView{}, fmt.Errorf("check sketch image: %w", err)
	}
	if file.Purpose != sketchFilePurpose || file.SizeBytes > domain.MaxSketchImageBytes || !slices.Contains(domain.SketchImageTypes, mediaType(file.ContentType)) {
		return SketchView{}, badImage
	}

	// Insert first, then claim the image, and never hold anything open in between: if somebody claimed the image in the
	// meantime, the new row is discarded (nobody has seen it).
	sk, err := s.store.CreateSketch(ctx, who.FacilityID, domain.Sketch{
		PatientID: patientID, VisitID: visitID, RecordID: in.RecordID, TemplateID: in.TemplateID, Title: strings.TrimSpace(in.Title),
		FileID: in.ImageFileID, Width: in.Width, Height: in.Height, Pins: in.Pins}, who.UserID, s.now())
	if err != nil {
		return SketchView{}, err
	}
	if err := s.files.Attach(ctx, who.UserID, in.ImageFileID, sk.ID); err != nil {
		if derr := s.store.DiscardSketch(ctx, who.FacilityID, sk.ID); derr != nil {
			return SketchView{}, fmt.Errorf("discard sketch after failed attach: %w", derr)
		}
		if errors.Is(err, domain.ErrNotFound) {
			return SketchView{}, badImage
		}
		return SketchView{}, fmt.Errorf("attach sketch image: %w", err)
	}
	meta := map[string]any{"visit_id": visitID, "record_id": in.RecordID, "pin_count": len(in.Pins)}
	if err := s.record(ctx, who, "sketch.create", "sketch", sk.ID, patientID, meta); err != nil {
		return SketchView{}, err
	}
	return s.sketchView(ctx, who, sk)
}

// mediaType drops the parameters of a media type ("image/png; charset=binary").
func mediaType(ct string) string {
	t, _, _ := strings.Cut(ct, ";")
	return strings.ToLower(strings.TrimSpace(t))
}

// sketchView signs the image URL. No transaction or store call is open here.
func (s *Service) sketchView(ctx context.Context, who authctx.Principal, sk domain.Sketch) (SketchView, error) {
	url, exp, err := s.files.URL(ctx, who.FacilityID, who.UserID, who.Role, sk.FileID)
	if err != nil {
		return SketchView{}, fmt.Errorf("sign sketch image: %w", err)
	}
	return SketchView{Sketch: sk, ImageURL: url, ImageURLExpiresAt: exp}, nil
}

// SketchQuery filters SketchesOfPatient.
type SketchQuery struct {
	VisitID, RecordID, TemplateID string
	Limit                         int
	Cursor                        *domain.Cursor
}

// SketchPage is a page of sketches, newest first.
type SketchPage struct {
	Rows []SketchView
	Next *domain.Cursor
}

// SketchesOfPatient lists a patient's sketches with image URLs, newest first, and records the access.
func (s *Service) SketchesOfPatient(ctx context.Context, who authctx.Principal, patientID string, q SketchQuery) (SketchPage, error) {
	if err := s.sketchAccess(who); err != nil {
		return SketchPage{}, err
	}
	if s.files == nil {
		return SketchPage{}, domain.ErrFilesUnavailable
	}
	if err := s.patient(ctx, who, patientID); err != nil {
		return SketchPage{}, err
	}
	fields := map[string]string{}
	if q.VisitID != "" && !uuidRe.MatchString(q.VisitID) {
		fields["visit_id"] = "must be a UUID"
	}
	if q.RecordID != "" && !uuidRe.MatchString(q.RecordID) {
		fields["record_id"] = "must be a UUID"
	}
	if q.TemplateID != "" && !domain.ValidSketchTemplate(q.TemplateID) {
		fields["template_id"] = "unknown template"
	}
	limit, lerr := pageLimit(q.Limit, domain.DefaultSketchList, domain.MaxSketchList)
	if lerr != nil {
		fields["limit"] = fmt.Sprintf("must be between 1 and %d", domain.MaxSketchList)
	}
	if len(fields) > 0 {
		return SketchPage{}, invalid(fields)
	}
	rows, err := s.store.ListSketches(ctx, who.FacilityID, patientID, domain.SketchFilter{
		VisitID: q.VisitID, RecordID: q.RecordID, TemplateID: q.TemplateID, Cursor: q.Cursor, Limit: limit})
	if err != nil {
		return SketchPage{}, err
	}
	var next *domain.Cursor
	if len(rows) > limit {
		rows = rows[:limit]
		next = &domain.Cursor{At: rows[limit-1].CreatedAt, ID: rows[limit-1].ID}
	}
	page := SketchPage{Rows: make([]SketchView, 0, len(rows)), Next: next}
	for _, sk := range rows {
		v, err := s.sketchView(ctx, who, sk)
		if err != nil {
			return SketchPage{}, err
		}
		page.Rows = append(page.Rows, v)
	}
	if err := s.record(ctx, who, "sketch.read", "sketch", "", patientID, map[string]any{"count": len(page.Rows)}); err != nil {
		return SketchPage{}, err
	}
	return page, nil
}

// GetSketch returns one sketch of the caller's facility with its image URL, and records the access.
func (s *Service) GetSketch(ctx context.Context, who authctx.Principal, id string) (SketchView, error) {
	if err := s.sketchAccess(who); err != nil {
		return SketchView{}, err
	}
	if s.files == nil {
		return SketchView{}, domain.ErrFilesUnavailable
	}
	if !uuidRe.MatchString(id) {
		return SketchView{}, domain.ErrNotFound
	}
	sk, err := s.store.GetSketch(ctx, who.FacilityID, id)
	if err != nil {
		return SketchView{}, err
	}
	v, err := s.sketchView(ctx, who, sk)
	if err != nil {
		return SketchView{}, err
	}
	if err := s.record(ctx, who, "sketch.read", "sketch", sk.ID, sk.PatientID, nil); err != nil {
		return SketchView{}, err
	}
	return v, nil
}

// RemoveSketch marks a sketch as entered in error. Its creator or the facility admin may; the image stays stored.
func (s *Service) RemoveSketch(ctx context.Context, who authctx.Principal, id string) error {
	if !who.HasFacility() || (!domain.CanUseSketches(who.Role) && !domain.CanRemoveAnySketch(who.Role)) {
		return domain.ErrForbidden
	}
	if !uuidRe.MatchString(id) {
		return domain.ErrNotFound
	}
	sk, err := s.store.GetSketch(ctx, who.FacilityID, id)
	if err != nil {
		return err
	}
	if sk.CreatedBy.ID != who.UserID && !domain.CanRemoveAnySketch(who.Role) {
		return domain.ErrForbidden
	}
	if err := s.store.RemoveSketch(ctx, who.FacilityID, id, who.UserID, s.now()); err != nil {
		return err
	}
	return s.record(ctx, who, "sketch.remove", "sketch", id, sk.PatientID, nil)
}

// CanReadSketchFile tells the files module whether the caller may download the image attached to the sketch: a doctor of
// the sketch's facility, while the sketch is not removed. It does not audit (the files module audits the download).
func (s *Service) CanReadSketchFile(ctx context.Context, who authctx.Principal, sketchID string) (bool, error) {
	if s.sketchAccess(who) != nil || !uuidRe.MatchString(sketchID) {
		return false, nil
	}
	if _, err := s.store.GetSketch(ctx, who.FacilityID, sketchID); err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}
