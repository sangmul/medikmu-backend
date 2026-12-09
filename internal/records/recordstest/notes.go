package recordstest

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/sangmul/medikmu-backend/internal/records/domain"
)

var _ domain.NotesStore = (*Store)(nil)

// Revisions returns the versions of a record kept as revisions (sign and every RevisionEvery-th autosave).
func (s *Store) Revisions(facilityID, recordID string) []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.revisions[key{facilityID, recordID}])
}

func copyRecord(r domain.Record) domain.Record {
	c := r
	c.Sections = make(map[string]string, len(r.Sections))
	for k, v := range r.Sections {
		c.Sections[k] = v
	}
	c.Addenda = slices.Clone(r.Addenda)
	if c.Addenda == nil {
		c.Addenda = []domain.Addendum{}
	}
	return c
}

// CreateRecord inserts a draft; a second record for a visit is a *RecordExistsError.
func (s *Store) CreateRecord(_ context.Context, facilityID string, in domain.NoteInput, at time.Time) (domain.Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if in.VisitID != "" {
		for k, r := range s.records {
			if k.facilityID == facilityID && r.VisitID == in.VisitID {
				return domain.Record{}, &domain.RecordExistsError{RecordID: r.ID}
			}
		}
	}
	s.seq++
	id := fmt.Sprintf("e0000000-0000-4000-8000-%012d", s.seq)
	r := &domain.Record{ID: id, PatientID: in.PatientID, VisitID: in.VisitID, Specialty: in.Specialty, Status: domain.RecordDraft,
		Version: 1, Sections: map[string]string{}, Doctor: s.person(in.DoctorID), CreatedAt: at, UpdatedAt: at}
	for k, v := range in.Sections {
		r.Sections[k] = v
	}
	s.records[key{facilityID, id}] = r
	return copyRecord(*r), nil
}

// GetRecord returns a record with its addenda.
func (s *Store) GetRecord(_ context.Context, facilityID, id string) (domain.Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.records[key{facilityID, id}]
	if !ok {
		return domain.Record{}, domain.ErrNotFound
	}
	return copyRecord(*r), nil
}

// guard applies the version lock shared by patch and sign.
func (s *Store) guard(facilityID, id string, version int) (*domain.Record, error) {
	r, ok := s.records[key{facilityID, id}]
	switch {
	case !ok:
		return nil, domain.ErrNotFound
	case r.Status == domain.RecordSigned:
		return nil, domain.ErrRecordSigned
	case r.Version != version:
		return nil, &domain.VersionConflictError{Current: r.Version}
	}
	return r, nil
}

// PatchRecord merges sections under the version lock.
func (s *Store) PatchRecord(_ context.Context, facilityID, id string, version int, set map[string]string, clear []string, _ string, at time.Time) (domain.Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.guard(facilityID, id, version)
	if err != nil {
		return domain.Record{}, err
	}
	for k, v := range set {
		r.Sections[k] = v
	}
	for _, k := range clear {
		delete(r.Sections, k)
	}
	r.Version++
	r.UpdatedAt = at
	if r.Version%domain.RevisionEvery == 0 {
		s.revisions[key{facilityID, id}] = append(s.revisions[key{facilityID, id}], r.Version)
	}
	return copyRecord(*r), nil
}

// SignRecord signs a draft under the version lock.
func (s *Store) SignRecord(_ context.Context, facilityID, id string, version int, actorID string, at time.Time) (domain.Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.guard(facilityID, id, version)
	if err != nil {
		return domain.Record{}, err
	}
	p := s.person(actorID)
	r.Status, r.SignedAt, r.SignedBy, r.UpdatedAt = domain.RecordSigned, &at, &p, at
	r.Version++
	s.revisions[key{facilityID, id}] = append(s.revisions[key{facilityID, id}], r.Version)
	return copyRecord(*r), nil
}

// AddAddendum appends to a signed record.
func (s *Store) AddAddendum(_ context.Context, facilityID, id, text, actorID string, at time.Time) (domain.Addendum, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.records[key{facilityID, id}]
	switch {
	case !ok:
		return domain.Addendum{}, domain.ErrNotFound
	case r.Status != domain.RecordSigned:
		return domain.Addendum{}, domain.ErrRecordNotSigned
	}
	s.seq++
	a := domain.Addendum{ID: fmt.Sprintf("f0000000-0000-4000-8000-%012d", s.seq), Text: text, AddedBy: s.person(actorID), CreatedAt: at}
	r.Addenda = append(r.Addenda, a)
	return a, nil
}

// ListRecords returns up to f.Limit+1 summaries newest first.
func (s *Store) ListRecords(_ context.Context, facilityID, patientID string, f domain.RecordFilter) ([]domain.RecordSummary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var rows []domain.RecordSummary
	for k, r := range s.records {
		if k.facilityID != facilityID || r.PatientID != patientID || (f.Status != "" && r.Status != f.Status) {
			continue
		}
		date := r.CreatedAt.Format("2006-01-02")
		if r.VisitID != "" {
			date = s.date(r.VisitID)
		}
		if (f.From != "" && date < f.From) || (f.To != "" && date > f.To) {
			continue
		}
		if f.Cursor != nil && !before(r.CreatedAt, r.ID, f.Cursor) {
			continue
		}
		row := domain.RecordSummary{ID: r.ID, VisitID: r.VisitID, Date: date, Specialty: r.Specialty, Status: r.Status, Doctor: r.Doctor, CreatedAt: r.CreatedAt}
		for _, ck := range domain.ChiefKeys {
			if v, ok := r.Sections[ck]; ok {
				row.Chief = v
				break
			}
		}
		if r.VisitID != "" {
			for dk, d := range s.diagnoses {
				if dk.facilityID == facilityID && d.VisitID == r.VisitID && d.Kind == domain.KindPrimary && d.RemovedAt == nil {
					row.PrimaryDiagnosis = &domain.DiagnosisRef{Code: d.Code, Title: d.Title}
				}
			}
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool {
		if !rows[i].CreatedAt.Equal(rows[j].CreatedAt) {
			return rows[i].CreatedAt.After(rows[j].CreatedAt)
		}
		return rows[i].ID > rows[j].ID
	})
	if len(rows) > f.Limit+1 {
		rows = rows[:f.Limit+1]
	}
	return rows, nil
}

// CountDrafts counts the doctor's drafts; "older than today" compares UTC days (the fake has no time zones).
func (s *Store) CountDrafts(_ context.Context, facilityID, doctorID string, now time.Time) (domain.DraftCount, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var c domain.DraftCount
	today := now.UTC().Format("2006-01-02")
	for k, r := range s.records {
		if k.facilityID != facilityID || r.Doctor.ID != doctorID || r.Status != domain.RecordDraft {
			continue
		}
		c.Drafts++
		if r.CreatedAt.UTC().Format("2006-01-02") < today {
			c.OlderThanToday++
		}
	}
	return c, nil
}

// ClaimUpdateAudit lets one caller per record per minute through.
func (s *Store) ClaimUpdateAudit(_ context.Context, facilityID, id string, at time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := key{facilityID, id}
	r, ok := s.records[k]
	if !ok || r.Status != domain.RecordDraft {
		return false, nil
	}
	if last, seen := s.lastAudit[k]; seen && last.After(at.Add(-time.Minute)) {
		return false, nil
	}
	s.lastAudit[k] = at
	return true, nil
}
