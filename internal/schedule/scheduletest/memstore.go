// Package scheduletest provides in-memory fakes for tests of the schedule module and of modules that consume it.
package scheduletest

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sangmul/medikmu-backend/internal/schedule/domain"
	"github.com/sangmul/medikmu-backend/internal/schedule/slots"
)

type key struct{ facilityID, userID string }

type doctorRow struct {
	timezone    string
	slotMinutes int
	bookable    bool
}

// MemStore is a goroutine-safe in-memory domain.Store with the same facility scoping as Postgres.
type MemStore struct {
	mu      sync.Mutex
	doctors map[key]doctorRow
	hours   map[key][]slots.HourRange
	leaves  []domain.Leave
	seq     int
}

// NewMemStore returns an empty store.
func NewMemStore() *MemStore {
	return &MemStore{doctors: map[key]doctorRow{}, hours: map[key][]slots.HourRange{}}
}

// AddDoctor registers a doctor member of a facility whose time zone is timezone.
func (m *MemStore) AddDoctor(facilityID, userID, timezone string, slotMinutes int, bookable bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.doctors[key{facilityID, userID}] = doctorRow{timezone, slotMinutes, bookable}
}

// SetBookable mirrors the doctors module's bookable flag.
func (m *MemStore) SetBookable(facilityID, userID string, bookable bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.doctors[key{facilityID, userID}]
	d.bookable = bookable
	m.doctors[key{facilityID, userID}] = d
}

func (m *MemStore) Doctor(_ context.Context, facilityID, userID string) (domain.Doctor, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.doctors[key{facilityID, userID}]
	if !ok {
		return domain.Doctor{}, domain.ErrNotFound
	}
	return domain.Doctor{UserID: userID, Timezone: d.timezone, SlotMinutes: d.slotMinutes, Bookable: d.bookable}, nil
}

func (m *MemStore) Hours(_ context.Context, facilityID, userID string) ([]slots.HourRange, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]slots.HourRange{}, m.hours[key{facilityID, userID}]...), nil
}

func (m *MemStore) ReplaceHours(_ context.Context, facilityID, userID string, hours []slots.HourRange) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.doctors[key{facilityID, userID}]; !ok {
		return domain.ErrNotFound
	}
	h := append([]slots.HourRange{}, hours...)
	sort.SliceStable(h, func(i, j int) bool {
		if h[i].Weekday != h[j].Weekday {
			return h[i].Weekday < h[j].Weekday
		}
		return h[i].StartMin < h[j].StartMin
	})
	m.hours[key{facilityID, userID}] = h
	return nil
}

func (m *MemStore) ListLeaves(_ context.Context, facilityID, userID, from, to string) ([]domain.Leave, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []domain.Leave{}
	for _, l := range m.leaves {
		if l.FacilityID == facilityID && l.DoctorID == userID && (from == "" || l.To >= from) && (to == "" || l.From <= to) {
			out = append(out, l)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].From < out[j].From })
	return out, nil
}

func (m *MemStore) CreateLeave(_ context.Context, l domain.Leave) (domain.Leave, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.doctors[key{l.FacilityID, l.DoctorID}]; !ok {
		return domain.Leave{}, domain.ErrNotFound
	}
	for _, e := range m.leaves {
		if e.FacilityID == l.FacilityID && e.DoctorID == l.DoctorID && e.From <= l.To && l.From <= e.To {
			return domain.Leave{}, &domain.LeaveOverlapError{From: e.From, To: e.To}
		}
	}
	m.seq++
	l.ID = fmt.Sprintf("e5b1c2d3-7a48-4f60-91b2-%012d", m.seq)
	m.leaves = append(m.leaves, l)
	return l, nil
}

func (m *MemStore) GetLeave(_ context.Context, facilityID, id string) (domain.Leave, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, l := range m.leaves {
		if l.FacilityID == facilityID && strings.EqualFold(l.ID, id) {
			return l, nil
		}
	}
	return domain.Leave{}, domain.ErrNotFound
}

func (m *MemStore) DeleteLeave(_ context.Context, facilityID, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, l := range m.leaves {
		if l.FacilityID == facilityID && strings.EqualFold(l.ID, id) {
			m.leaves = append(m.leaves[:i], m.leaves[i+1:]...)
			return nil
		}
	}
	return domain.ErrNotFound
}

// Appointments is a fake domain.Appointments holding a fixed list of visits per doctor. A visit is busy and booked
// unless its status is cancelled or open.
type Appointments struct {
	mu     sync.Mutex
	visits map[key][]domain.Visit
}

// NewAppointments returns an empty fake.
func NewAppointments() *Appointments { return &Appointments{visits: map[key][]domain.Visit{}} }

// Add records a visit of a doctor.
func (a *Appointments) Add(facilityID, doctorID string, v domain.Visit) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.visits[key{facilityID, doctorID}] = append(a.visits[key{facilityID, doctorID}], v)
}

func (a *Appointments) Busy(_ context.Context, facilityID, doctorID string, from, to time.Time) ([]slots.Interval, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []slots.Interval
	for _, v := range a.visits[key{facilityID, doctorID}] {
		end := v.StartsAt.Add(time.Duration(v.Minutes) * time.Minute)
		if v.Status != "cancelled" && v.Status != "open" && v.StartsAt.Before(to) && from.Before(end) {
			out = append(out, slots.Interval{Start: v.StartsAt, End: end})
		}
	}
	return out, nil
}

func (a *Appointments) Booked(_ context.Context, facilityID, doctorID string, from, to time.Time) ([]domain.Visit, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []domain.Visit
	for _, v := range a.visits[key{facilityID, doctorID}] {
		if v.Status == "booked" && !v.StartsAt.Before(from) && v.StartsAt.Before(to) {
			out = append(out, v)
		}
	}
	return out, nil
}
