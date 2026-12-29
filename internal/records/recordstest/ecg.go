package recordstest

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/sangmul/medikmu-backend/internal/records/domain"
)

var (
	_ domain.EcgStore       = (*Store)(nil)
	_ domain.SpecialtyStore = (*Store)(nil)
	_ domain.EcgFiles       = (*Files)(nil)
	_ domain.LabSeries      = (*Labs)(nil)
)

// --- ECG ---

// CreateEcg inserts a recording. A device file already used by another recording is refused like the unique index does.
func (s *Store) CreateEcg(_ context.Context, facilityID string, e domain.Ecg, createdBy string, at time.Time) (domain.Ecg, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ecgs == nil {
		s.ecgs = map[key]*domain.Ecg{}
	}
	if e.SourceFileID != "" {
		for _, r := range s.ecgs {
			if r.SourceFileID == e.SourceFileID {
				return domain.Ecg{}, domain.ErrNotFound
			}
		}
	}
	s.seq++
	e.ID = fmt.Sprintf("e1000000-0000-4000-8000-%012d", s.seq)
	e.CreatedBy = s.person(createdBy)
	e.CreatedAt = at
	e.InvertedTLeads = slices.Clone(e.InvertedTLeads)
	s.ecgs[key{facilityID, e.ID}] = &e
	return e, nil
}

// DiscardEcg deletes the row.
func (s *Store) DiscardEcg(_ context.Context, facilityID, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.ecgs, key{facilityID, id})
	return nil
}

// GetEcg returns a recording of the facility.
func (s *Store) GetEcg(_ context.Context, facilityID, id string) (domain.Ecg, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.ecgs[key{facilityID, id}]
	if !ok {
		return domain.Ecg{}, domain.ErrNotFound
	}
	return *e, nil
}

// ListEcg returns up to limit+1 recordings, newest first.
func (s *Store) ListEcg(_ context.Context, facilityID, patientID string, cursor *domain.Cursor, limit int) ([]domain.Ecg, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []domain.Ecg
	for k, e := range s.ecgs {
		if k.facilityID != facilityID || e.PatientID != patientID || (cursor != nil && !before(e.RecordedAt, e.ID, cursor)) {
			continue
		}
		out = append(out, *e)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].RecordedAt.Equal(out[j].RecordedAt) {
			return out[i].RecordedAt.After(out[j].RecordedAt)
		}
		return out[i].ID > out[j].ID
	})
	if len(out) > limit+1 {
		out = out[:limit+1]
	}
	return out, nil
}

// UpdateEcgInterpretation replaces the interpretation.
func (s *Store) UpdateEcgInterpretation(_ context.Context, facilityID, id, interpretation string) (domain.Ecg, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.ecgs[key{facilityID, id}]
	if !ok {
		return domain.Ecg{}, domain.ErrNotFound
	}
	e.Interpretation = interpretation
	return *e, nil
}

// ReviewEcg marks the recording reviewed once.
func (s *Store) ReviewEcg(_ context.Context, facilityID, id, actorID string, at time.Time) (domain.Ecg, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.ecgs[key{facilityID, id}]
	if !ok {
		return domain.Ecg{}, domain.ErrNotFound
	}
	if e.ReviewedAt != nil {
		return domain.Ecg{}, domain.ErrAlreadyReviewed
	}
	p := s.person(actorID)
	e.ReviewedBy, e.ReviewedAt = &p, &at
	return *e, nil
}

// --- specialty entries ---

type specialtyRow struct {
	facilityID string
	entry      domain.SpecialtyEntry
}

// CreateSpecialty appends an entry.
func (s *Store) CreateSpecialty(_ context.Context, facilityID string, e domain.SpecialtyEntry, createdBy string, at time.Time) (domain.SpecialtyEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	e.ID = fmt.Sprintf("e2000000-0000-4000-8000-%012d", s.seq)
	e.CreatedBy = s.person(createdBy)
	e.CreatedAt = at
	e.Data = slices.Clone(e.Data)
	s.specialty = append(s.specialty, &specialtyRow{facilityID: facilityID, entry: e})
	return e, nil
}

// ListSpecialty returns up to Limit+1 entries of one kind, newest first.
func (s *Store) ListSpecialty(_ context.Context, facilityID, patientID string, f domain.SpecialtyFilter) ([]domain.SpecialtyEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []domain.SpecialtyEntry
	for _, r := range s.specialty {
		e := r.entry
		switch {
		case r.facilityID != facilityID || e.PatientID != patientID || e.Kind != f.Kind:
		case f.Cursor != nil && !before(e.CreatedAt, e.ID, f.Cursor):
		case f.From != nil && e.CreatedAt.Before(*f.From):
		case f.To != nil && !e.CreatedAt.Before(*f.To):
		default:
			out = append(out, e)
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

// --- labs ---

// Labs is a fake domain.LabSeries: results registered with Add, filtered like the real port.
type Labs struct{ rows []labRow }

type labRow struct {
	facilityID, patientID, code string
	point                       domain.LabPoint
}

// Add registers a result.
func (l *Labs) Add(facilityID, patientID, code string, p domain.LabPoint) {
	l.rows = append(l.rows, labRow{facilityID, patientID, code, p})
}

// LabResults returns the matching results newest first (the service sorts them).
func (l *Labs) LabResults(_ context.Context, facilityID, patientID, code, from, to string, limit int) ([]domain.LabPoint, error) {
	var out []domain.LabPoint
	for _, r := range l.rows {
		if r.facilityID != facilityID || r.patientID != patientID || r.code != code ||
			(from != "" && r.point.Date < from) || (to != "" && r.point.Date > to) {
			continue
		}
		out = append(out, r.point)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Date > out[j].Date })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
