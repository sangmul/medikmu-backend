package rxtest

import (
	"context"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/sangmul/medikmu-backend/internal/prescriptions/domain"
)

// Settings is a fake settings port: the facilities that require a pharmacist.
type Settings struct {
	mu       sync.Mutex
	Required map[string]bool
}

// PharmacistRequired implements domain.Settings.
func (s *Settings) PharmacistRequired(_ context.Context, facilityID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Required[facilityID], nil
}

// Notifier records the notices it was given.
type Notifier struct {
	mu                            sync.Mutex
	ReturnedNotices, ReadyNotices []domain.Notice
	Err                           error
}

// Returned implements domain.Notifier.
func (n *Notifier) Returned(_ context.Context, x domain.Notice) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.ReturnedNotices = append(n.ReturnedNotices, x)
	return n.Err
}

// Ready implements domain.Notifier.
func (n *Notifier) Ready(_ context.Context, x domain.Notice) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.ReadyNotices = append(n.ReadyNotices, x)
	return n.Err
}

// Dispenser is a fake dispense hook.
type Dispenser struct {
	mu    sync.Mutex
	Err   error
	Calls []string // prescription ids
}

// Dispense implements domain.Dispenser.
func (d *Dispenser) Dispense(_ context.Context, p domain.PharmacyRx) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.Calls = append(d.Calls, p.ID)
	return d.Err
}

func (s *Store) atPharmacy(r *row, pharmacyID string) bool {
	return r.Destination != nil && r.Destination.Kind == domain.DestPharmacy && r.Destination.PharmacyID == pharmacyID && r.SentAt != nil
}

func (s *Store) pharmacyView(r *row) domain.PharmacyRx {
	prof, _ := s.patients.Profile(context.Background(), r.facilityID, r.patientID)
	pay := s.PaymentTypes[r.patientID]
	if pay == "" {
		pay = "private"
	}
	out := domain.PharmacyRx{ID: r.ID, Number: r.Number, Status: r.Status,
		Patient:  domain.PharmacyPatient{FullName: prof.FullName, BirthDate: prof.BirthDate, Sex: prof.Sex, Allergies: slices.Clone(prof.Allergies), PaymentType: pay},
		WeightKg: r.WeightKg, PrescriberName: s.People[r.Doctor.ID], PrescriberFacility: s.Facilities[r.facilityID], Items: cloneItems(r.Items),
		VerifiedByName: s.People[r.verifiedBy], VerifiedAt: r.VerifiedAt, ReadyAt: r.ReadyAt, PharmacyNote: r.PharmacyNote, ReturnReason: r.ReturnReason,
		CollectedAt: r.CollectedAt, PatientID: r.patientID, PrescriberFacilityID: r.facilityID, PrescriberID: r.Doctor.ID,
		History: slices.Clone(r.History)}
	if out.Patient.Allergies == nil {
		out.Patient.Allergies = []string{}
	}
	if r.SentAt != nil {
		out.SentAt = *r.SentAt
	}
	if r.collection != nil {
		out.CollectedByName = r.collection.CollectorName
		if r.collection.Kind == domain.CollectedByPatient {
			out.CollectedByName = prof.FullName
		}
	}
	return out
}

// PharmacyList implements domain.PharmacyStore.
func (s *Store) PharmacyList(_ context.Context, f domain.PharmacyFilter) ([]domain.PharmacyRx, domain.PharmacyCounts, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var counts domain.PharmacyCounts
	var rows []*row
	for _, r := range s.rows {
		if !s.atPharmacy(r, f.PharmacyID) {
			continue
		}
		switch r.Status {
		case domain.StatusSentToPharmacy:
			counts.SentToPharmacy++
		case domain.StatusPreparing:
			counts.Preparing++
		case domain.StatusReadyForPickup:
			counts.ReadyForPickup++
		case domain.StatusCollected:
			if r.CollectedAt != nil && r.CollectedAt.Format("2006-01-02") == f.Now.UTC().Format("2006-01-02") {
				counts.CollectedToday++
			}
		}
		v := s.pharmacyView(r)
		day := r.SentAt.Format("2006-01-02")
		switch {
		case len(f.Statuses) > 0 && !slices.Contains(f.Statuses, r.Status),
			f.Q != "" && !strings.Contains(strings.ToLower(v.Patient.FullName), strings.ToLower(f.Q)) && !strings.Contains(strings.ToLower(r.Number), strings.ToLower(f.Q)),
			f.From != "" && day < f.From, f.To != "" && day > f.To:
			continue
		}
		if f.Cursor != nil && !r.SentAt.Before(f.Cursor.At) && (!r.SentAt.Equal(f.Cursor.At) || r.ID >= f.Cursor.ID) {
			continue
		}
		rows = append(rows, r)
	}
	sort.Slice(rows, func(i, j int) bool {
		if !rows[i].SentAt.Equal(*rows[j].SentAt) {
			return rows[i].SentAt.After(*rows[j].SentAt)
		}
		return rows[i].ID > rows[j].ID
	})
	if len(rows) > f.Limit+1 {
		rows = rows[:f.Limit+1]
	}
	out := make([]domain.PharmacyRx, len(rows))
	for i, r := range rows {
		out[i] = s.pharmacyView(r)
	}
	return out, counts, nil
}

func (s *Store) atPharmacyRow(pharmacyID, id string) (*row, error) {
	r, ok := s.rows[id]
	if !ok || !s.atPharmacy(r, pharmacyID) {
		return nil, domain.ErrNotFound
	}
	return r, nil
}

// PharmacyGet implements domain.PharmacyStore.
func (s *Store) PharmacyGet(_ context.Context, pharmacyID, id string) (domain.PharmacyRx, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.atPharmacyRow(pharmacyID, id)
	if err != nil {
		return domain.PharmacyRx{}, err
	}
	return s.pharmacyView(r), nil
}

// PharmacyTransition implements domain.PharmacyStore.
func (s *Store) PharmacyTransition(ctx context.Context, pharmacyID, id string, in domain.TransitionInput) (domain.PharmacyRx, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.atPharmacyRow(pharmacyID, id)
	if err != nil {
		return domain.PharmacyRx{}, err
	}
	if !domain.CanTransition(r.Status, in.To) {
		return domain.PharmacyRx{}, &domain.InvalidTransitionError{From: r.Status, To: in.To}
	}
	if in.Guard != nil {
		if err := in.Guard(ctx, s.pharmacyView(r)); err != nil {
			return domain.PharmacyRx{}, err
		}
	}
	if in.Dispense != nil {
		if err := in.Dispense(ctx, s.pharmacyView(r)); err != nil {
			return domain.PharmacyRx{}, err
		}
	}
	at := in.At.UTC()
	r.Status, r.UpdatedAt = in.To, at
	if in.Note != "" {
		r.PharmacyNote = in.Note
	}
	switch in.To {
	case domain.StatusPreparing:
		r.verifiedBy, r.VerifiedAt = in.ActorID, &at
	case domain.StatusReadyForPickup:
		r.ReadyAt = &at
	case domain.StatusReturnedToDoctor:
		r.ReturnReason = in.Reason
	case domain.StatusCollected:
		r.CollectedAt, r.collection = &at, in.Collection
	}
	r.History = append(r.History, domain.StatusEvent{Status: in.To, At: at})
	return s.pharmacyView(r), nil
}

// Resend implements domain.PharmacyStore.
func (s *Store) Resend(_ context.Context, facilityID, id string, in domain.ResendInput) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.get(facilityID, id)
	if err != nil {
		return err
	}
	if r.Status != domain.StatusReturnedToDoctor {
		return &domain.InvalidTransitionError{From: r.Status, To: domain.StatusSentToPharmacy}
	}
	if !r.UpdatedAt.Equal(in.ExpectedUpdatedAt.UTC()) {
		return domain.ErrChanged
	}
	at := in.At.UTC()
	d := in.Destination
	r.Destination, r.Status, r.SentAt, r.UpdatedAt = &d, domain.StatusSentToPharmacy, &at, at
	r.verifiedBy, r.VerifiedAt, r.ReadyAt, r.ReturnReason, r.PharmacyNote = "", nil, nil, "", ""
	r.History = append(r.History, domain.StatusEvent{Status: domain.StatusSentToPharmacy, At: at})
	return nil
}

// Planner is a fake domain.StockPlanner.
type Planner struct {
	Plan_ domain.DispensePlan
	Saved []SavedChecks
	Seen  [][]domain.PlanItem
}

// SavedChecks is one stored snapshot.
type SavedChecks struct {
	PharmacyID, PrescriptionID, ActorID, Forced string
	Checks                                      []domain.RxCheck
}

// Plan implements domain.StockPlanner.
func (p *Planner) Plan(_ context.Context, _ string, items []domain.PlanItem) (domain.DispensePlan, error) {
	p.Seen = append(p.Seen, items)
	return p.Plan_, nil
}

// SaveChecks implements domain.StockPlanner.
func (p *Planner) SaveChecks(_ context.Context, pharmacyID, prescriptionID, actorID string, checks []domain.RxCheck, forced string) error {
	p.Saved = append(p.Saved, SavedChecks{pharmacyID, prescriptionID, actorID, forced, checks})
	return nil
}
