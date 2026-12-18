// Package appointmentstest provides in-memory fakes for tests of the appointments module and of the modules that
// consume it: a Store with the same facility scoping, overlap rule and booking-code uniqueness as Postgres, and a
// Schedule.
package appointmentstest

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/sangmul/medikmu-backend/internal/appointments/domain"
)

type key struct{ facilityID, id string }

type row struct {
	a      domain.Appointment
	events []domain.Event
	// cancelledAt etc. are not needed by the domain; completedAt lets tests mark a visit done on a given day.
	completedAt *time.Time
}

// MemStore is a goroutine-safe in-memory domain.Store.
type MemStore struct {
	mu       sync.Mutex
	seq      int
	tz       map[string]string
	doctors  map[key]domain.Person
	patients map[key]domain.PatientRef
	users    map[string]string
	rows     map[string]*row
	callSeq  map[string]int64
	requests map[string]*domain.Request
	settings map[string]domain.CallSettings
}

var _ domain.Store = (*MemStore)(nil)

// NewMemStore returns an empty store.
func NewMemStore() *MemStore {
	return &MemStore{tz: map[string]string{}, doctors: map[key]domain.Person{}, patients: map[key]domain.PatientRef{},
		users: map[string]string{}, rows: map[string]*row{}, callSeq: map[string]int64{}, requests: map[string]*domain.Request{},
		settings: map[string]domain.CallSettings{}}
}

// AddFacility registers a facility and its time zone.
func (m *MemStore) AddFacility(id, timezone string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tz[id] = timezone
}

// AddDoctor registers a doctor member of a facility.
func (m *MemStore) AddDoctor(facilityID, id, name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.doctors[key{facilityID, id}] = domain.Person{ID: id, FullName: name}
	m.users[id] = name
}

// AddUser registers a user whose name appears as an event actor.
func (m *MemStore) AddUser(id, name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.users[id] = name
}

// AddPatient registers a registered patient of a facility.
func (m *MemStore) AddPatient(facilityID string, p domain.PatientRef) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.patients[key{facilityID, p.ID}] = p
}

// SetStatus forces a status (tests of rules that depend on the visit flow, which later issues implement).
func (m *MemStore) SetStatus(id, status string, completedAt *time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.rows[id]
	r.a.Status = status
	r.completedAt = completedAt
}

func (m *MemStore) Timezone(_ context.Context, facilityID string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	tz, ok := m.tz[facilityID]
	if !ok {
		return "", domain.ErrNotFound
	}
	return tz, nil
}

func (m *MemStore) Doctor(_ context.Context, facilityID, doctorID string) (domain.Person, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if d, ok := m.doctors[key{facilityID, doctorID}]; ok {
		return d, nil
	}
	return domain.Person{}, domain.ErrDoctorNotFound
}

func (m *MemStore) hydrate(a domain.Appointment) domain.Appointment {
	a.Doctor.FullName = m.doctors[key{a.FacilityID, a.Doctor.ID}].FullName
	if a.Patient != nil {
		if p, ok := m.patients[key{a.FacilityID, a.Patient.ID}]; ok {
			cp := p
			a.Patient = &cp
		}
	}
	return a
}

func (m *MemStore) active(a domain.Appointment) bool { return domain.Occupies(a.Status, a.Kind) }

// conflict returns the occupying appointment of the doctor overlapping [start, start+minutes), ignoring exclude.
func (m *MemStore) conflict(facilityID, doctorID string, start time.Time, minutes int, exclude string) *domain.SlotTakenError {
	end := start.Add(time.Duration(minutes) * time.Minute)
	var rows []*row
	for id, r := range m.rows {
		if id != exclude && r.a.FacilityID == facilityID && r.a.Doctor.ID == doctorID && m.active(r.a) &&
			r.a.StartsAt.Before(end) && start.Before(r.a.EndsAt) {
			rows = append(rows, r)
		}
	}
	if len(rows) == 0 {
		return nil
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].a.StartsAt.Before(rows[j].a.StartsAt) })
	loc, err := time.LoadLocation(m.tz[facilityID])
	if err != nil {
		loc = time.UTC
	}
	return &domain.SlotTakenError{ConflictID: rows[0].a.ID, ConflictTime: rows[0].a.StartsAt.In(loc).Format("15:04")}
}

func (m *MemStore) Create(_ context.Context, a domain.Appointment, actorID string) (domain.Appointment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.createLocked(a, actorID)
}

// createLocked is Create with m.mu held.
func (m *MemStore) createLocked(a domain.Appointment, actorID string) (domain.Appointment, error) {
	if _, ok := m.doctors[key{a.FacilityID, a.Doctor.ID}]; !ok {
		return domain.Appointment{}, domain.ErrDoctorNotFound
	}
	if a.Patient != nil {
		if _, ok := m.patients[key{a.FacilityID, a.Patient.ID}]; !ok {
			return domain.Appointment{}, domain.ErrPatientNotFound
		}
	}
	if a.BookingCode != "" {
		for _, r := range m.rows {
			if r.a.FacilityID == a.FacilityID && r.a.BookingCode == a.BookingCode {
				return domain.Appointment{}, domain.ErrCodeTaken
			}
		}
	}
	a.EndsAt = a.StartsAt.Add(time.Duration(a.Minutes) * time.Minute)
	a.Status = domain.StatusBooked
	if domain.Occupies(a.Status, a.Kind) {
		if c := m.conflict(a.FacilityID, a.Doctor.ID, a.StartsAt, a.Minutes, ""); c != nil {
			return domain.Appointment{}, c
		}
	}
	m.seq++
	a.ID = fmt.Sprintf("00000000-0000-4000-8000-%012d", m.seq)
	r := &row{a: a}
	r.events = append(r.events, m.event(domain.StatusBooked, a.CreatedAt, actorID))
	m.rows[a.ID] = r
	return m.hydrate(r.a), nil
}

func (m *MemStore) event(status string, at time.Time, actorID string) domain.Event {
	e := domain.Event{Status: status, At: at}
	if actorID != "" {
		e.Actor = &domain.Person{ID: actorID, FullName: m.users[actorID]}
	}
	return e
}

func (m *MemStore) find(facilityID, id string) (*row, bool) {
	r, ok := m.rows[id]
	if !ok || r.a.FacilityID != facilityID {
		return nil, false
	}
	return r, true
}

func (m *MemStore) Get(_ context.Context, facilityID, id string) (domain.Appointment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, ok := m.find(facilityID, id); ok {
		return m.hydrate(r.a), nil
	}
	return domain.Appointment{}, domain.ErrNotFound
}

func (m *MemStore) Events(_ context.Context, facilityID, id string) ([]domain.Event, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, ok := m.find(facilityID, id); ok {
		return slices.Clone(r.events), nil
	}
	return []domain.Event{}, nil
}

func (m *MemStore) Update(_ context.Context, facilityID, id string, ch domain.Change) (domain.Appointment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.find(facilityID, id)
	if !ok {
		return domain.Appointment{}, domain.ErrNotFound
	}
	if ch.RequireBooked && r.a.Status != domain.StatusBooked {
		return domain.Appointment{}, domain.ErrNotMovable
	}
	next := r.a
	if ch.DoctorID != nil {
		if _, ok := m.doctors[key{facilityID, *ch.DoctorID}]; !ok {
			return domain.Appointment{}, domain.ErrDoctorNotFound
		}
		next.Doctor.ID = *ch.DoctorID
	}
	if ch.StartsAt != nil {
		next.StartsAt = *ch.StartsAt
	}
	if ch.Minutes != nil {
		next.Minutes = *ch.Minutes
	}
	if ch.Reason != nil {
		next.Reason = *ch.Reason
	}
	if ch.Note != nil {
		next.Note = *ch.Note
	}
	if ch.Room != nil {
		next.Room = *ch.Room
	}
	next.EndsAt = next.StartsAt.Add(time.Duration(next.Minutes) * time.Minute)
	if m.active(next) {
		if c := m.conflict(facilityID, next.Doctor.ID, next.StartsAt, next.Minutes, id); c != nil {
			return domain.Appointment{}, c
		}
	}
	next.UpdatedAt = r.a.UpdatedAt.Add(time.Second)
	r.a = next
	return m.hydrate(r.a), nil
}

func (m *MemStore) Cancel(_ context.Context, facilityID, id, actorID, reason string, at time.Time) (domain.Appointment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.find(facilityID, id)
	if !ok {
		return domain.Appointment{}, domain.ErrNotFound
	}
	switch {
	case r.a.Status == domain.StatusCancelled:
		return m.hydrate(r.a), nil
	case !domain.Cancellable(r.a.Status):
		return domain.Appointment{}, domain.ErrNotCancellable
	}
	r.a.Status = domain.StatusCancelled
	r.events = append(r.events, m.event(domain.StatusCancelled, at, actorID))
	r.a.CancelReason = reason
	return m.hydrate(r.a), nil
}

func (m *MemStore) List(_ context.Context, facilityID string, f domain.ListFilter) ([]domain.Appointment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []domain.Appointment
	for _, r := range m.rows {
		a := r.a
		if a.FacilityID != facilityID || a.StartsAt.Before(f.From) || !a.StartsAt.Before(f.To) {
			continue
		}
		if f.DoctorID != "" && a.Doctor.ID != f.DoctorID {
			continue
		}
		if f.PatientID != "" && (a.Patient == nil || a.Patient.ID != f.PatientID) {
			continue
		}
		if len(f.Statuses) > 0 && !slices.Contains(f.Statuses, a.Status) {
			continue
		}
		if len(f.Kinds) > 0 && !slices.Contains(f.Kinds, a.Kind) {
			continue
		}
		out = append(out, m.hydrate(a))
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].StartsAt.Equal(out[j].StartsAt) {
			return out[i].StartsAt.Before(out[j].StartsAt)
		}
		return out[i].ID < out[j].ID
	})
	if f.Cursor != nil {
		i := sort.Search(len(out), func(i int) bool {
			if !out[i].StartsAt.Equal(f.Cursor.StartsAt) {
				return out[i].StartsAt.After(f.Cursor.StartsAt)
			}
			return out[i].ID > f.Cursor.ID
		})
		out = out[i:]
	}
	if len(out) > f.Limit+1 {
		out = out[:f.Limit+1]
	}
	return out, nil
}

func (m *MemStore) Counts(_ context.Context, facilityID, tz string, from, to time.Time, doctorID string) ([]domain.DayCount, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, err
	}
	counts := map[string]int{}
	for _, r := range m.rows {
		a := r.a
		if a.FacilityID != facilityID || !m.active(a) || a.StartsAt.Before(from) || !a.StartsAt.Before(to) {
			continue
		}
		if doctorID != "" && a.Doctor.ID != doctorID {
			continue
		}
		counts[a.StartsAt.In(loc).Format("2006-01-02")]++
	}
	out := []domain.DayCount{}
	for d, n := range counts {
		out = append(out, domain.DayCount{Date: d, Count: n})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Date < out[j].Date })
	return out, nil
}

func (m *MemStore) Busy(_ context.Context, facilityID, doctorID string, from, to time.Time) ([]domain.Interval, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []domain.Interval{}
	for _, r := range m.rows {
		a := r.a
		if a.FacilityID == facilityID && a.Doctor.ID == doctorID && m.active(a) && a.StartsAt.Before(to) && a.EndsAt.After(from) {
			out = append(out, domain.Interval{Start: a.StartsAt, End: a.EndsAt})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Start.Before(out[j].Start) })
	return out, nil
}

func (m *MemStore) Booked(_ context.Context, facilityID, doctorID string, from, to time.Time) ([]domain.BookedVisit, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []domain.BookedVisit{}
	for _, r := range m.rows {
		a := m.hydrate(r.a)
		if a.FacilityID != facilityID || a.Doctor.ID != doctorID || a.Kind == domain.KindOpen || a.Status != domain.StatusBooked ||
			a.StartsAt.Before(from) || !a.StartsAt.Before(to) {
			continue
		}
		name := ""
		switch {
		case a.Patient != nil:
			name = a.Patient.FullName
		case a.RequestedPatient != nil:
			name = a.RequestedPatient.FullName
		}
		out = append(out, domain.BookedVisit{ID: a.ID, StartsAt: a.StartsAt, Minutes: a.Minutes, PatientName: name, Reason: a.Reason, Status: a.Status})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StartsAt.Before(out[j].StartsAt) })
	return out, nil
}

func (m *MemStore) PatientVisits(_ context.Context, facilityID, tz string, patientIDs []string, now time.Time) (map[string]domain.PatientVisits, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, err
	}
	want := map[string]bool{}
	for _, id := range patientIDs {
		want[id] = true
	}
	out := map[string]domain.PatientVisits{}
	lastDone := map[string]time.Time{}
	for _, r := range m.rows {
		a := r.a
		if a.FacilityID != facilityID || a.Patient == nil || !want[a.Patient.ID] || a.Kind == domain.KindOpen {
			continue
		}
		v := out[a.Patient.ID]
		if a.StartsAt.After(now) && a.Status != domain.StatusCancelled && a.Status != domain.StatusNoShow && a.Status != domain.StatusDone {
			if v.NextAppointmentAt == nil || a.StartsAt.Before(*v.NextAppointmentAt) {
				t := a.StartsAt
				v.NextAppointmentAt = &t
			}
		}
		if a.Status == domain.StatusDone {
			at := a.StartsAt
			if r.completedAt != nil {
				at = *r.completedAt
			}
			if at.After(lastDone[a.Patient.ID]) {
				lastDone[a.Patient.ID] = at
				v.LastVisitDate = at.In(loc).Format("2006-01-02")
			}
		}
		out[a.Patient.ID] = v
	}
	return out, nil
}

// Schedule is a fake domain.Schedule: leave per doctor and facility, working hours as a simple predicate.
type Schedule struct {
	mu     sync.Mutex
	leaves map[string]domain.Leave // key facility|doctor|date
	// Within decides HoursAt; nil means always within hours (room "R1").
	Within func(start time.Time, minutes int) bool
}

var _ domain.Schedule = (*Schedule)(nil)

// NewSchedule returns a schedule without leave where every time is within hours.
func NewSchedule() *Schedule { return &Schedule{leaves: map[string]domain.Leave{}} }

// AddLeave puts the doctor on leave on the civil date.
func (s *Schedule) AddLeave(facilityID, doctorID, date, until, leaveType string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.leaves[facilityID+"|"+doctorID+"|"+date] = domain.Leave{Until: until, Type: leaveType}
}

func (s *Schedule) LeaveOn(_ context.Context, facilityID, doctorID, date string) (*domain.Leave, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if l, ok := s.leaves[facilityID+"|"+doctorID+"|"+date]; ok {
		return &l, nil
	}
	return nil, nil
}

func (s *Schedule) HoursAt(_ context.Context, _, _ string, start time.Time, minutes int) (bool, string, error) {
	if s.Within != nil && !s.Within(start, minutes) {
		return false, "", nil
	}
	return true, "R1", nil
}
