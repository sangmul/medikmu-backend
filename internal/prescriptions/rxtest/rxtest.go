// Package rxtest holds in-memory fakes of the prescriptions module's ports for service and HTTP tests: a Store with the
// same facility scoping, draft-only editing, gapless numbering and void rules as Postgres, and fake Visits, Patients,
// Signer, Weights, Pharmacies and SafetyChecker ports.
package rxtest

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sangmul/medikmu-backend/internal/prescriptions/domain"
)

var (
	_ domain.Store         = (*Store)(nil)
	_ domain.Visits        = (*Visits)(nil)
	_ domain.Patients      = (*Patients)(nil)
	_ domain.Signer        = (*Signer)(nil)
	_ domain.Weights       = (*Weights)(nil)
	_ domain.Pharmacies    = (*Pharmacies)(nil)
	_ domain.PharmacyStore = (*Store)(nil)
	_ domain.Settings      = (*Settings)(nil)
	_ domain.Notifier      = (*Notifier)(nil)
	_ domain.Dispenser     = (*Dispenser)(nil)
	_ domain.SafetyChecker = (*Safety)(nil)
)

// Patients is a fake patients port: patients live in one facility.
type Patients struct {
	mu       sync.Mutex
	profiles map[string]domain.PatientProfile
	facility map[string]string
	mrn      map[string]string
}

// NewPatients returns an empty fake.
func NewPatients() *Patients {
	return &Patients{profiles: map[string]domain.PatientProfile{}, facility: map[string]string{}, mrn: map[string]string{}}
}

// Add registers a patient of a facility.
func (p *Patients) Add(facilityID string, prof domain.PatientProfile, mrn string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.profiles[prof.ID], p.facility[prof.ID], p.mrn[prof.ID] = prof, facilityID, mrn
}

// Profile implements domain.Patients.
func (p *Patients) Profile(_ context.Context, facilityID, id string) (domain.PatientProfile, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.facility[id] != facilityID {
		return domain.PatientProfile{}, domain.ErrNotFound
	}
	return p.profiles[id], nil
}

// Visits is a fake appointments port. Calls records "complete:<visit>" for every completion.
type Visits struct {
	mu       sync.Mutex
	visits   map[string]domain.VisitRef
	facility map[string]string
	Calls    []string
	// CompleteErr makes Complete fail.
	CompleteErr error
}

// NewVisits returns an empty fake.
func NewVisits() *Visits {
	return &Visits{visits: map[string]domain.VisitRef{}, facility: map[string]string{}}
}

// Add registers a visit of a facility.
func (v *Visits) Add(facilityID string, ref domain.VisitRef) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.visits[ref.ID], v.facility[ref.ID] = ref, facilityID
}

// Visit implements domain.Visits.
func (v *Visits) Visit(_ context.Context, facilityID, id string) (domain.VisitRef, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.facility[id] != facilityID {
		return domain.VisitRef{}, domain.ErrNotFound
	}
	return v.visits[id], nil
}

// Complete implements domain.Visits.
func (v *Visits) Complete(_ context.Context, facilityID, _, visitID string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.CompleteErr != nil {
		return v.CompleteErr
	}
	if v.facility[visitID] != facilityID {
		return domain.ErrNotFound
	}
	ref := v.visits[visitID]
	ref.Status = "done"
	v.visits[visitID] = ref
	v.Calls = append(v.Calls, "complete:"+visitID)
	return nil
}

// Status returns the status of a visit.
func (v *Visits) Status(id string) string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.visits[id].Status
}

// Signer is a fake signing port: the valid PIN and the valid tokens (each single use) are set by the test.
type Signer struct {
	mu     sync.Mutex
	Pin    string
	Tokens map[string]bool // token -> unused
	// Err is returned instead of checking (a locked or unset PIN).
	Err error
	// Calls counts Authorize calls that did not fail on Err.
	Calls int
}

// NewSigner returns a signer that accepts PIN 482916 and the tokens added with AddToken.
func NewSigner() *Signer { return &Signer{Pin: "482916", Tokens: map[string]bool{}} }

// AddToken registers an unused single-use token.
func (s *Signer) AddToken(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Tokens[token] = true
}

// Authorize implements domain.Signer.
func (s *Signer) Authorize(_ context.Context, _, pin, token string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Err != nil {
		return s.Err
	}
	s.Calls++
	switch {
	case token != "":
		if !s.Tokens[token] {
			return domain.ErrInvalidPin
		}
		s.Tokens[token] = false
		return nil
	case pin != "" && pin == s.Pin:
		return nil
	}
	return domain.ErrInvalidPin
}

// Weights is a fake weights port.
type Weights struct{ ByPatient map[string]float64 }

// LatestWeightKg implements domain.Weights.
func (w *Weights) LatestWeightKg(_ context.Context, _, patientID string) (float64, bool, error) {
	kg, ok := w.ByPatient[patientID]
	return kg, ok, nil
}

// Pharmacies is a fake directory: id -> name, with the facility that may send to it.
type Pharmacies struct{ Names map[string]string }

// Pharmacy implements domain.Pharmacies.
func (p *Pharmacies) Pharmacy(_ context.Context, _, id string) (domain.Pharmacy, error) {
	name, ok := p.Names[id]
	if !ok {
		return domain.Pharmacy{}, domain.ErrPharmacyNotFound
	}
	return domain.Pharmacy{ID: id, Name: name}, nil
}

// Directory implements domain.Pharmacies: the entries of Listings, or one per name.
func (p *Pharmacies) Directory(_ context.Context, _ string, q domain.PharmacyQuery) ([]domain.PharmacyListing, error) {
	var out []domain.PharmacyListing
	for id, name := range p.Names {
		if q.Q == "" || strings.Contains(strings.ToLower(name), strings.ToLower(q.Q)) {
			out = append(out, domain.PharmacyListing{ID: id, Name: name, Kind: domain.PharmacyExternal})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	if q.Limit > 0 && len(out) > q.Limit {
		out = out[:q.Limit]
	}
	return out, nil
}

// Safety is a fake safety engine returning the issues the test set.
type Safety struct {
	Issues []domain.SafetyIssue
	Passed []string
	Seen   []domain.SafetyRequest
}

// Check implements domain.SafetyChecker.
func (s *Safety) Check(_ context.Context, in domain.SafetyRequest) (domain.SafetyResult, error) {
	s.Seen = append(s.Seen, in)
	return domain.SafetyResult{Issues: s.Issues, Passed: s.Passed}, nil
}

type row struct {
	facilityID string
	domain.Prescription
	patientID string
	// Pharmacy bookkeeping the Postgres store keeps in columns.
	signedBy   string
	verifiedBy string
	collection *domain.Collection
}

// Store is a goroutine-safe in-memory domain.Store.
type Store struct {
	mu       sync.Mutex
	patients *Patients
	People   map[string]string // user id -> name
	rows     map[string]*row
	counters map[string]int
	seq      int
	// Dates maps a prescription id to the facility-local signing day (default: the UTC day).
	Dates map[string]string
	// PaymentTypes and Facilities feed the pharmacy's view: a patient's payment type, and a facility's name.
	PaymentTypes map[string]string
	Facilities   map[string]string
}

// NewStore returns an empty store that reads patient names from patients.
func NewStore(patients *Patients) *Store {
	return &Store{patients: patients, People: map[string]string{}, rows: map[string]*row{}, counters: map[string]int{}, Dates: map[string]string{},
		PaymentTypes: map[string]string{}, Facilities: map[string]string{}}
}

func (s *Store) id() string {
	s.seq++
	return fmt.Sprintf("e0000000-0000-4000-8000-%012d", s.seq)
}

func cloneItems(in []domain.Item) []domain.Item {
	out := make([]domain.Item, len(in))
	for i, it := range in {
		if it.Compound != nil {
			c := *it.Compound
			c.Ingredients = slices.Clone(c.Ingredients)
			it.Compound = &c
		}
		out[i] = it
	}
	return out
}

func (s *Store) assign(items []domain.Item) []domain.Item {
	out := cloneItems(items)
	for i := range out {
		out[i].ID = s.id()
	}
	return out
}

func (s *Store) view(r *row) domain.Prescription {
	p := r.Prescription
	p.Items = cloneItems(p.Items)
	p.History = slices.Clone(p.History)
	if p.History == nil {
		p.History = []domain.StatusEvent{}
	}
	p.Doctor.FullName = s.People[p.Doctor.ID]
	p.VerifiedByName = s.People[r.verifiedBy]
	if r.collection != nil {
		p.CollectedByName = r.collection.CollectorName
	}
	if prof, err := s.patients.Profile(context.Background(), r.facilityID, r.patientID); err == nil {
		p.Patient = domain.PatientRef{ID: prof.ID, FullName: prof.FullName, MRN: s.patients.mrn[prof.ID], BirthDate: prof.BirthDate}
	}
	return p
}

func (s *Store) get(facilityID, id string) (*row, error) {
	r, ok := s.rows[id]
	if !ok || r.facilityID != facilityID {
		return nil, domain.ErrNotFound
	}
	return r, nil
}

// CreateDraft implements domain.Store.
func (s *Store) CreateDraft(_ context.Context, facilityID string, in domain.NewDraft) (domain.Prescription, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.patients.Profile(context.Background(), facilityID, in.PatientID); err != nil {
		return domain.Prescription{}, err
	}
	r := &row{facilityID: facilityID, patientID: in.PatientID}
	r.ID, r.Status, r.VisitID, r.Doctor = s.id(), domain.StatusDraft, in.VisitID, domain.Person{ID: in.DoctorID}
	r.WeightKg, r.WeightSource, r.Items = in.WeightKg, in.WeightSource, s.assign(in.Items)
	r.CreatedAt, r.UpdatedAt = in.At.UTC(), in.At.UTC()
	s.rows[r.ID] = r
	return s.view(r), nil
}

// Get implements domain.Store.
func (s *Store) Get(_ context.Context, facilityID, id string) (domain.Prescription, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.get(facilityID, id)
	if err != nil {
		return domain.Prescription{}, err
	}
	return s.view(r), nil
}

// ReplaceDraft implements domain.Store.
func (s *Store) ReplaceDraft(_ context.Context, facilityID, id string, in domain.DraftContent) (domain.Prescription, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.get(facilityID, id)
	if err != nil {
		return domain.Prescription{}, err
	}
	if r.Status != domain.StatusDraft && r.Status != domain.StatusReturnedToDoctor {
		return domain.Prescription{}, domain.ErrSigned
	}
	r.VisitID, r.WeightKg, r.WeightSource, r.Items, r.UpdatedAt = in.VisitID, in.WeightKg, in.WeightSource, s.assign(in.Items), in.At.UTC()
	return s.view(r), nil
}

// DeleteDraft implements domain.Store.
func (s *Store) DeleteDraft(_ context.Context, facilityID, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.get(facilityID, id)
	if err != nil {
		return err
	}
	if r.Status != domain.StatusDraft {
		return domain.ErrSigned
	}
	delete(s.rows, id)
	return nil
}

// Sign implements domain.Store.
func (s *Store) Sign(_ context.Context, facilityID, id string, in domain.SignInput) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.get(facilityID, id)
	if err != nil {
		return "", err
	}
	if r.Status != domain.StatusDraft {
		return "", domain.ErrSigned
	}
	if !r.UpdatedAt.Equal(in.ExpectedUpdatedAt.UTC()) {
		return "", domain.ErrChanged
	}
	year := in.At.UTC().Year()
	key := fmt.Sprintf("%s|%d", facilityID, year)
	s.counters[key]++
	at := in.At.UTC()
	r.Number = fmt.Sprintf("RX-%02d-%06d", year%100, s.counters[key])
	r.Status, r.SignedAt, r.UpdatedAt, r.signedBy = in.Status, &at, at, in.ActorID
	d := in.Destination
	r.Destination = &d
	if in.Status == domain.StatusSentToPharmacy {
		r.SentAt = &at
	}
	r.History = append(r.History, domain.StatusEvent{Status: in.Status, At: at})
	return r.Number, nil
}

// Void implements domain.Store.
func (s *Store) Void(_ context.Context, facilityID, id string, in domain.VoidInput) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.get(facilityID, id)
	if err != nil {
		return err
	}
	switch r.Status {
	case domain.StatusDraft:
		return domain.ErrNotSigned
	case domain.StatusVoid:
		return domain.ErrAlreadyVoid
	case domain.StatusCollected:
		return domain.ErrCollected
	case domain.StatusPreparing, domain.StatusReadyForPickup:
		return domain.ErrInPreparation
	}
	at := in.At.UTC()
	r.Status, r.VoidedAt, r.VoidReason, r.UpdatedAt = domain.StatusVoid, &at, in.Reason, at
	r.History = append(r.History, domain.StatusEvent{Status: domain.StatusVoid, At: at})
	return nil
}

// SetStatus moves a prescription to any status (tests of the states the pharmacy hand-off will produce).
func (s *Store) SetStatus(id, status string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows[id].Status = status
}

// List implements domain.Store (the date filters compare the UTC day).
func (s *Store) List(_ context.Context, facilityID string, f domain.ListFilter) ([]domain.Summary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var rows []*row
	for _, r := range s.rows {
		day := r.CreatedAt.Format("2006-01-02")
		switch {
		case r.facilityID != facilityID,
			r.Status == domain.StatusDraft && r.Doctor.ID != f.ViewerID,
			f.DoctorID != "" && r.Doctor.ID != f.DoctorID,
			f.PatientID != "" && r.patientID != f.PatientID,
			f.VisitID != "" && r.VisitID != f.VisitID,
			len(f.Statuses) > 0 && !slices.Contains(f.Statuses, r.Status),
			f.From != "" && day < f.From,
			f.To != "" && day > f.To:
			continue
		}
		if f.Cursor != nil && !r.CreatedAt.Before(f.Cursor.At) && (!r.CreatedAt.Equal(f.Cursor.At) || r.ID >= f.Cursor.ID) {
			continue
		}
		rows = append(rows, r)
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
	out := make([]domain.Summary, 0, len(rows))
	for _, r := range rows {
		v := s.view(r)
		names := make([]string, len(r.Items))
		for i, it := range r.Items {
			names[i] = it.Name
		}
		sum := domain.Summary{ID: r.ID, Number: r.Number, Status: r.Status, PatientID: r.patientID, PatientName: v.Patient.FullName,
			ItemsSummary: strings.Join(names, ", "), SignedAt: r.SignedAt, CreatedAt: r.CreatedAt}
		if r.Destination != nil {
			sum.DestinationName = r.Destination.PharmacyName
		}
		out = append(out, sum)
	}
	return out, nil
}

// CurrentMedicines implements domain.Store.
func (s *Store) CurrentMedicines(_ context.Context, facilityID, patientID string, since time.Time) ([]domain.MedicineRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var rows []*row
	for _, r := range s.rows {
		if r.facilityID == facilityID && r.patientID == patientID && r.Status != domain.StatusDraft && r.Status != domain.StatusVoid &&
			r.SignedAt != nil && !r.SignedAt.Before(since) {
			rows = append(rows, r)
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if !rows[i].SignedAt.Equal(*rows[j].SignedAt) {
			return rows[i].SignedAt.After(*rows[j].SignedAt)
		}
		return rows[i].ID > rows[j].ID
	})
	var out []domain.MedicineRow
	for _, r := range rows {
		day := r.SignedAt.Format("2006-01-02")
		if d, ok := s.Dates[r.ID]; ok {
			day = d
		}
		for _, it := range r.Items {
			out = append(out, domain.MedicineRow{PrescriptionID: r.ID, SignedAt: *r.SignedAt, SinceDate: day, Item: it})
		}
	}
	return out, nil
}

// IDsForVisit implements domain.Store.
func (s *Store) IDsForVisit(_ context.Context, facilityID, visitID string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var rows []*row
	for _, r := range s.rows {
		if r.facilityID == facilityID && r.VisitID == visitID && r.Status != domain.StatusDraft && r.Status != domain.StatusVoid {
			rows = append(rows, r)
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].CreatedAt.Before(rows[j].CreatedAt) })
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.ID
	}
	return out, nil
}
