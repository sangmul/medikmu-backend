// Package recordstest provides in-memory fakes for tests of the records module and of the modules that consume it: a
// Store with the same facility scoping, replace-with-history, one-primary-per-visit and soft-remove rules as
// Postgres, and fake Visits and Patients ports.
package recordstest

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/sangmul/medikmu-backend/internal/records/domain"
)

type key struct{ facilityID, id string }

// Store is a goroutine-safe in-memory service.Store.
type Store struct {
	mu        sync.Mutex
	seq       int
	names     map[string]string
	vitals    map[key]domain.Vitals
	history   map[key][]domain.Vitals
	diagnoses map[key]*domain.Diagnosis
	catalog   []domain.Icd10
	records   map[key]*domain.Record
	revisions map[key][]int // record -> versions kept as revisions
	lastAudit map[key]time.Time
	sketches  map[key]*sketchRow
	odonto    map[key][]domain.OdontogramRevision // patient -> revisions, oldest first
	odontoCur map[key][]map[string]domain.Tooth   // patient -> teeth per revision
	ecgs      map[key]*domain.Ecg
	specialty []*specialtyRow
	// VisitDates maps a visit to its facility-local date, filled by tests (default "2026-12-01").
	VisitDates map[string]string
}

// NewStore returns an empty store with the given catalog.
func NewStore(catalog ...domain.Icd10) *Store {
	return &Store{names: map[string]string{}, vitals: map[key]domain.Vitals{}, history: map[key][]domain.Vitals{},
		diagnoses: map[key]*domain.Diagnosis{}, catalog: catalog,
		records: map[key]*domain.Record{}, revisions: map[key][]int{}, lastAudit: map[key]time.Time{},
		sketches: map[key]*sketchRow{}, odonto: map[key][]domain.OdontogramRevision{}, odontoCur: map[key][]map[string]domain.Tooth{}, VisitDates: map[string]string{}}
}

// AddUser registers the name shown for a user id.
func (s *Store) AddUser(id, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.names[id] = name
}

// History returns the replaced vitals sets of a visit, oldest first.
func (s *Store) History(facilityID, visitID string) []domain.Vitals {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]domain.Vitals(nil), s.history[key{facilityID, visitID}]...)
}

func (s *Store) person(id string) domain.Person { return domain.Person{ID: id, FullName: s.names[id]} }

func (s *Store) date(visitID string) string {
	if d, ok := s.VisitDates[visitID]; ok {
		return d
	}
	return "2026-12-01"
}

// --- vitals ---

// SaveVitals inserts or replaces the visit's set.
func (s *Store) SaveVitals(_ context.Context, facilityID, visitID, patientID, actorID string, v domain.Vitals, at time.Time) (domain.Vitals, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := key{facilityID, visitID}
	old, exists := s.vitals[k]
	if exists {
		s.history[k] = append(s.history[k], old)
	}
	v.VisitID, v.PatientID, v.Date, v.MeasuredAt, v.MeasuredBy = visitID, patientID, s.date(visitID), at, s.person(actorID)
	s.vitals[k] = v
	return v, !exists, nil
}

// VisitVitals returns the set of a visit.
func (s *Store) VisitVitals(_ context.Context, facilityID, visitID string) (domain.Vitals, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.vitals[key{facilityID, visitID}]
	if !ok {
		return domain.Vitals{}, domain.ErrNotFound
	}
	return v, nil
}

// PatientVitals returns up to f.Limit+1 sets, newest first.
func (s *Store) PatientVitals(_ context.Context, facilityID, patientID string, f domain.VitalsFilter) ([]domain.Vitals, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var rows []domain.Vitals
	for k, v := range s.vitals {
		if k.facilityID != facilityID || v.PatientID != patientID {
			continue
		}
		if (f.From != "" && v.Date < f.From) || (f.To != "" && v.Date > f.To) {
			continue
		}
		if f.Cursor != nil && !before(v.MeasuredAt, v.VisitID, f.Cursor) {
			continue
		}
		rows = append(rows, v)
	}
	sort.Slice(rows, func(i, j int) bool {
		if !rows[i].MeasuredAt.Equal(rows[j].MeasuredAt) {
			return rows[i].MeasuredAt.After(rows[j].MeasuredAt)
		}
		return rows[i].VisitID > rows[j].VisitID
	})
	if len(rows) > f.Limit+1 {
		rows = rows[:f.Limit+1]
	}
	return rows, nil
}

// VitalsForVisits answers for many visits.
func (s *Store) VitalsForVisits(_ context.Context, facilityID string, visitIDs []string) (map[string]domain.Vitals, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]domain.Vitals{}
	for _, id := range visitIDs {
		if v, ok := s.vitals[key{facilityID, id}]; ok {
			out[id] = v
		}
	}
	return out, nil
}

func before(at time.Time, id string, c *domain.Cursor) bool {
	return at.Before(c.At) || (at.Equal(c.At) && id < c.ID)
}

// --- diagnoses ---

func (s *Store) primaryTaken(facilityID, visitID, exceptID string) bool {
	for k, d := range s.diagnoses {
		if k.facilityID == facilityID && d.VisitID == visitID && d.Kind == domain.KindPrimary && d.RemovedAt == nil && d.ID != exceptID {
			return true
		}
	}
	return false
}

// CreateDiagnosis inserts d.
func (s *Store) CreateDiagnosis(_ context.Context, facilityID string, d domain.Diagnosis) (domain.Diagnosis, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d.Kind == domain.KindPrimary && d.VisitID != "" && s.primaryTaken(facilityID, d.VisitID, "") {
		return domain.Diagnosis{}, domain.ErrPrimaryExists
	}
	s.seq++
	d.ID = fmt.Sprintf("00000000-0000-4000-8000-%012d", s.seq)
	d.CreatedAt = time.Date(2026, 12, 1, 0, 0, s.seq, 0, time.UTC)
	d.AddedBy = s.person(d.AddedBy.ID)
	cp := d
	s.diagnoses[key{facilityID, d.ID}] = &cp
	return cp, nil
}

// GetDiagnosis returns a diagnosis that is not removed.
func (s *Store) GetDiagnosis(_ context.Context, facilityID, id string) (domain.Diagnosis, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.diagnoses[key{facilityID, id}]
	if !ok || d.RemovedAt != nil {
		return domain.Diagnosis{}, domain.ErrNotFound
	}
	return *d, nil
}

// SaveDiagnosis writes the editable fields.
func (s *Store) SaveDiagnosis(_ context.Context, facilityID string, in domain.Diagnosis) (domain.Diagnosis, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.diagnoses[key{facilityID, in.ID}]
	if !ok || d.RemovedAt != nil {
		return domain.Diagnosis{}, domain.ErrNotFound
	}
	if in.Kind == domain.KindPrimary && d.VisitID != "" && s.primaryTaken(facilityID, d.VisitID, d.ID) {
		return domain.Diagnosis{}, domain.ErrPrimaryExists
	}
	d.Code, d.Title, d.Kind, d.Status, d.Note, d.ResolvedOn = in.Code, in.Title, in.Kind, in.Status, in.Note, in.ResolvedOn
	return *d, nil
}

// RemoveDiagnosis soft-removes a diagnosis.
func (s *Store) RemoveDiagnosis(_ context.Context, facilityID, id, _, reason string, at time.Time) (domain.Diagnosis, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.diagnoses[key{facilityID, id}]
	if !ok || d.RemovedAt != nil {
		return domain.Diagnosis{}, domain.ErrNotFound
	}
	d.RemovedAt, d.RemovedReason = &at, reason
	return *d, nil
}

// ListDiagnoses returns up to f.Limit+1 entries newest first.
func (s *Store) ListDiagnoses(_ context.Context, facilityID, patientID string, f domain.DiagnosisFilter) ([]domain.Diagnosis, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var rows []domain.Diagnosis
	for k, d := range s.diagnoses {
		if k.facilityID != facilityID || d.PatientID != patientID || (d.RemovedAt != nil && !f.IncludeRemoved) {
			continue
		}
		if len(f.Statuses) > 0 && !contains(f.Statuses, d.Status) {
			continue
		}
		if f.VisitID != "" && d.VisitID != f.VisitID {
			continue
		}
		if f.Cursor != nil && !before(d.CreatedAt, d.ID, f.Cursor) {
			continue
		}
		rows = append(rows, *d)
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

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// --- ICD-10 ---

// SearchIcd10 ranks the in-memory catalog.
func (s *Store) SearchIcd10(_ context.Context, q, lang string, limit int) ([]domain.Icd10, error) {
	return domain.RankIcd10(s.catalog, q, lang, limit), nil
}

// GetIcd10 returns the entry for a normalized code.
func (s *Store) GetIcd10(_ context.Context, code string) (domain.Icd10, error) {
	for _, e := range s.catalog {
		if e.Code == code {
			return e, nil
		}
	}
	return domain.Icd10{}, domain.ErrNotFound
}

// --- ports ---

// Visit is a visit known to the fake Visits port.
type Visit struct {
	FacilityID string
	domain.VisitRef
}

// Visits is a fake domain.Visits.
type Visits struct {
	mu     sync.Mutex
	visits map[string]Visit
	// Today is the facility-local day returned by LocalDate.
	Today string
	// DayOf, when set, maps an instant to its local day instead of Today (time zone tests).
	DayOf func(time.Time) string
	// CompleteErr, when set, is returned by Complete (the visit stays as it is).
	CompleteErr error
	// Completed lists the visits Complete moved to done, in order.
	Completed []string
	// Open is what OpenVisit returns per patient.
	Open map[string]domain.OpenVisit
}

var _ domain.Visits = (*Visits)(nil)

// NewVisits returns an empty fake whose local day is 2026-12-01.
func NewVisits() *Visits {
	return &Visits{visits: map[string]Visit{}, Today: "2026-12-01", Open: map[string]domain.OpenVisit{}}
}

// Add registers or replaces a visit.
func (v *Visits) Add(facilityID string, ref domain.VisitRef) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.visits[ref.ID] = Visit{FacilityID: facilityID, VisitRef: ref}
}

// Visit returns a visit of the facility.
func (v *Visits) Visit(_ context.Context, facilityID, id string) (domain.VisitRef, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	x, ok := v.visits[id]
	if !ok || x.FacilityID != facilityID {
		return domain.VisitRef{}, domain.ErrNotFound
	}
	return x.VisitRef, nil
}

// LocalDate returns DayOf(t) when set, else Today.
func (v *Visits) LocalDate(_ context.Context, _ string, t time.Time) (string, error) {
	if v.DayOf != nil {
		return v.DayOf(t), nil
	}
	return v.Today, nil
}

// Patients is a fake domain.Patients.
type Patients struct {
	mu       sync.Mutex
	set      map[key]bool
	profiles map[key]domain.PatientProfile
}

var _ domain.Patients = (*Patients)(nil)

// NewPatients returns an empty fake.
func NewPatients() *Patients {
	return &Patients{set: map[key]bool{}, profiles: map[key]domain.PatientProfile{}}
}

// Add registers a patient of a facility.
func (p *Patients) Add(facilityID, id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.set[key{facilityID, id}] = true
}

// Exists reports whether the patient belongs to the facility.
func (p *Patients) Exists(_ context.Context, facilityID, id string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.set[key{facilityID, id}], nil
}

// OpenVisit returns the visit registered in Open for the patient.
func (v *Visits) OpenVisit(_ context.Context, _, patientID string) (*domain.OpenVisit, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if o, ok := v.Open[patientID]; ok {
		return &o, nil
	}
	return nil, nil
}

// Complete marks the visit done (or returns CompleteErr).
func (v *Visits) Complete(_ context.Context, facilityID, _, visitID string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.CompleteErr != nil {
		return v.CompleteErr
	}
	x, ok := v.visits[visitID]
	if !ok || x.FacilityID != facilityID {
		return domain.ErrNotFound
	}
	x.Status = "done"
	v.visits[visitID] = x
	v.Completed = append(v.Completed, visitID)
	return nil
}

// SetProfile registers the chart header projection of a patient (and the patient itself).
func (p *Patients) SetProfile(facilityID string, pr domain.PatientProfile) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.set[key{facilityID, pr.ID}] = true
	p.profiles[key{facilityID, pr.ID}] = pr
}

// Profile returns the projection set with SetProfile, or a bare one with just the id for a patient added with Add.
func (p *Patients) Profile(_ context.Context, facilityID, id string) (domain.PatientProfile, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.set[key{facilityID, id}] {
		return domain.PatientProfile{}, domain.ErrNotFound
	}
	if pr, ok := p.profiles[key{facilityID, id}]; ok {
		return pr, nil
	}
	return domain.PatientProfile{ID: id}, nil
}

// Doctors is a fake domain.Doctors: the specialty per doctor id, general_practice when unknown.
type Doctors struct {
	mu          sync.Mutex
	specialties map[string]string
}

var _ domain.Doctors = (*Doctors)(nil)

// NewDoctors returns an empty fake.
func NewDoctors() *Doctors { return &Doctors{specialties: map[string]string{}} }

// Set registers the profile specialty of a doctor.
func (d *Doctors) Set(doctorID, specialty string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.specialties[doctorID] = specialty
}

// Specialty returns the registered specialty or general_practice (the profile default).
func (d *Doctors) Specialty(_ context.Context, _, doctorID string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if s, ok := d.specialties[doctorID]; ok {
		return s, nil
	}
	return "general_practice", nil
}
