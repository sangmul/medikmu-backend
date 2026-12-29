package recordstest

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/sangmul/medikmu-backend/internal/records/domain"
)

var (
	_ domain.SketchStore     = (*Store)(nil)
	_ domain.OdontogramStore = (*Store)(nil)
	_ domain.SketchFiles     = (*Files)(nil)
)

type sketchRow struct {
	facilityID string
	sketch     domain.Sketch
	createdAt  time.Time
	removed    bool
}

// CreateSketch inserts a sketch. A file that already belongs to a sketch is refused like the unique index does.
func (s *Store) CreateSketch(_ context.Context, facilityID string, sk domain.Sketch, createdBy string, at time.Time) (domain.Sketch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.sketches {
		if r.sketch.FileID == sk.FileID {
			return domain.Sketch{}, domain.ErrNotFound
		}
	}
	if sk.RecordID != "" {
		rec, ok := s.records[key{facilityID, sk.RecordID}]
		switch {
		case !ok || rec.PatientID != sk.PatientID:
			return domain.Sketch{}, domain.ErrNotFound
		case rec.Signed():
			return domain.Sketch{}, domain.ErrRecordSigned
		}
	}
	s.seq++
	sk.ID = fmt.Sprintf("a0000000-0000-4000-8000-%012d", s.seq)
	sk.CreatedBy = s.person(createdBy)
	sk.CreatedAt = at
	sk.Pins = slices.Clone(sk.Pins)
	s.sketches[key{facilityID, sk.ID}] = &sketchRow{facilityID: facilityID, sketch: sk, createdAt: at}
	return sk, nil
}

// DiscardSketch deletes the row.
func (s *Store) DiscardSketch(_ context.Context, facilityID, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sketches, key{facilityID, id})
	return nil
}

// GetSketch returns a sketch that is not removed.
func (s *Store) GetSketch(_ context.Context, facilityID, id string) (domain.Sketch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.sketches[key{facilityID, id}]
	if !ok || r.removed {
		return domain.Sketch{}, domain.ErrNotFound
	}
	return r.sketch, nil
}

// ListSketches returns up to Limit+1 sketches, newest first.
func (s *Store) ListSketches(_ context.Context, facilityID, patientID string, f domain.SketchFilter) ([]domain.Sketch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []domain.Sketch
	for k, r := range s.sketches {
		sk := r.sketch
		switch {
		case k.facilityID != facilityID || r.removed || sk.PatientID != patientID:
		case f.VisitID != "" && sk.VisitID != f.VisitID:
		case f.RecordID != "" && sk.RecordID != f.RecordID:
		case f.TemplateID != "" && sk.TemplateID != f.TemplateID:
		case f.Cursor != nil && !before(sk.CreatedAt, sk.ID, f.Cursor):
		default:
			out = append(out, sk)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID > out[j].ID
	})
	if len(out) > f.Limit+1 {
		out = out[:f.Limit+1]
	}
	return out, nil
}

// RemoveSketch marks a sketch removed.
func (s *Store) RemoveSketch(_ context.Context, facilityID, id, _ string, _ time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.sketches[key{facilityID, id}]
	if !ok || r.removed {
		return domain.ErrNotFound
	}
	r.removed = true
	return nil
}

// SketchIDsForVisit returns the visit's sketches that are not removed, oldest first.
func (s *Store) SketchIDsForVisit(_ context.Context, facilityID, visitID string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var rows []*sketchRow
	for k, r := range s.sketches {
		if k.facilityID == facilityID && !r.removed && r.sketch.VisitID == visitID {
			rows = append(rows, r)
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		return rows[i].createdAt.Before(rows[j].createdAt) || (rows[i].createdAt.Equal(rows[j].createdAt) && rows[i].sketch.ID < rows[j].sketch.ID)
	})
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.sketch.ID)
	}
	return out, nil
}

// --- odontogram ---

// CurrentOdontogram returns the latest revision or an empty chart.
func (s *Store) CurrentOdontogram(_ context.Context, facilityID, patientID string) (domain.Odontogram, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.currentOdontogram(facilityID, patientID), nil
}

func (s *Store) currentOdontogram(facilityID, patientID string) domain.Odontogram {
	k := key{facilityID, patientID}
	revs := s.odonto[k]
	o := domain.Odontogram{PatientID: patientID, Teeth: map[string]domain.Tooth{}}
	if len(revs) == 0 {
		return o
	}
	last := revs[len(revs)-1]
	at, by := last.SavedAt, last.SavedBy
	o.Revision, o.UpdatedAt, o.UpdatedBy = last.Revision, &at, &by
	maps.Copy(o.Teeth, s.odontoCur[k][len(revs)-1])
	return o
}

// SaveOdontogram appends a revision while the base is still the latest.
func (s *Store) SaveOdontogram(_ context.Context, facilityID string, in domain.OdontogramSave) (domain.Odontogram, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := key{facilityID, in.PatientID}
	if cur := s.currentOdontogram(facilityID, in.PatientID); cur.Revision != in.BaseRevision {
		return domain.Odontogram{}, &domain.RevisionConflictError{Current: cur.Revision}
	}
	s.seq++
	rev := domain.OdontogramRevision{ID: fmt.Sprintf("d0000000-0000-4000-8000-%012d", s.seq), Revision: in.BaseRevision + 1, SavedAt: in.At,
		SavedBy: s.person(in.ActorID), VisitID: in.VisitID, ChangedTeeth: slices.Clone(in.Changed)}
	s.odonto[k] = append(s.odonto[k], rev)
	s.odontoCur[k] = append(s.odontoCur[k], maps.Clone(in.Teeth))
	return s.currentOdontogram(facilityID, in.PatientID), nil
}

// ListOdontogramRevisions returns up to limit+1 revisions, newest first, after the cursor row.
func (s *Store) ListOdontogramRevisions(_ context.Context, facilityID, patientID string, cursor *domain.Cursor, limit int) ([]domain.OdontogramRevision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	revs := s.odonto[key{facilityID, patientID}]
	below := len(revs) + 1
	if cursor != nil {
		below = 0
		for _, r := range revs {
			if r.ID == cursor.ID {
				below = r.Revision
			}
		}
	}
	var out []domain.OdontogramRevision
	for i := len(revs) - 1; i >= 0 && len(out) < limit+1; i-- {
		if revs[i].Revision < below {
			r := revs[i]
			r.ChangedTeeth = slices.Clone(r.ChangedTeeth)
			out = append(out, r)
		}
	}
	return out, nil
}

// --- files ---

// FakeFile is a file known to the Files fake.
type FakeFile struct {
	ID, Owner, Purpose, ContentType string
	SizeBytes                       int64
	AttachedTo                      string
}

// Files is a fake domain.SketchFiles: files registered with Add, claimed once, with URLs that name the caller.
type Files struct {
	mu    sync.Mutex
	files map[string]*FakeFile
	// AttachErr, when set, makes Attach fail (a lost race).
	AttachErr error
	// URLs counts the signed URLs handed out.
	URLs int
}

// NewFiles returns an empty fake.
func NewFiles() *Files { return &Files{files: map[string]*FakeFile{}} }

// Add registers a ready, unattached file uploaded by owner.
func (f *Files) Add(file FakeFile) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[file.ID] = &file
}

// AttachedTo returns the sketch id the file is bound to ("" when free).
func (f *Files) AttachedTo(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if x, ok := f.files[id]; ok {
		return x.AttachedTo
	}
	return ""
}

// Uploaded returns the owner's free file.
func (f *Files) Uploaded(_ context.Context, userID, fileID string) (domain.FileInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	x, ok := f.files[fileID]
	if !ok || x.Owner != userID || x.AttachedTo != "" {
		return domain.FileInfo{}, domain.ErrNotFound
	}
	return domain.FileInfo{ID: x.ID, Purpose: x.Purpose, ContentType: x.ContentType, SizeBytes: x.SizeBytes}, nil
}

// Attach claims the owner's free file.
func (f *Files) Attach(_ context.Context, userID, fileID, sketchID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.AttachErr != nil {
		return f.AttachErr
	}
	x, ok := f.files[fileID]
	if !ok || x.Owner != userID || x.AttachedTo != "" {
		return domain.ErrNotFound
	}
	x.AttachedTo = sketchID
	return nil
}

// URL signs a URL that names the file and the facility of the caller.
func (f *Files) URL(_ context.Context, facilityID, _, _, fileID string) (string, time.Time, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.URLs++
	return "https://files.test/" + fileID + "?fac=" + facilityID, time.Date(2026, 12, 2, 3, 30, 0, 0, time.UTC), nil
}
