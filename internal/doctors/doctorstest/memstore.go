// Package doctorstest provides an in-memory domain.Store for tests of the doctors module.
package doctorstest

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sangmul/medikmu-backend/internal/doctors/domain"
)

type member struct {
	facilityID, userID, role, name, email string
	joinedAt                              time.Time
}

type key struct{ facilityID, userID string }

// MemStore is a goroutine-safe in-memory domain.Store with the same facility scoping as Postgres.
type MemStore struct {
	mu       sync.Mutex
	members  []member
	profiles map[key]domain.Doctor
	creds    map[string][2]string // user id -> person-level STR, SIP number (practitioner_credentials)
}

// NewMemStore returns an empty store.
func NewMemStore() *MemStore {
	return &MemStore{profiles: map[key]domain.Doctor{}, creds: map[string][2]string{}}
}

// AddMember registers a team member (any role). Only role "doctor" members appear in the directory.
func (m *MemStore) AddMember(facilityID, userID, role, fullName, email string, joinedAt time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.members = append(m.members, member{facilityID, userID, role, fullName, email, joinedAt})
}

// SetCredentials records a person's STR and SIP numbers as registered at invite acceptance (practitioner_credentials);
// they read through to a doctor profile that has none of its own.
func (m *MemStore) SetCredentials(userID, strNumber, sipNumber string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.creds[userID] = [2]string{strNumber, sipNumber}
}

// RemoveMember drops the membership but keeps the profile row (it is hidden, not deleted).
func (m *MemStore) RemoveMember(facilityID, userID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := m.members[:0]
	for _, e := range m.members {
		if e.facilityID != facilityID || e.userID != userID {
			out = append(out, e)
		}
	}
	m.members = out
}

func (m *MemStore) doctor(facilityID, userID string) (domain.Doctor, bool) {
	for _, e := range m.members {
		if e.facilityID == facilityID && e.userID == userID && e.role == "doctor" {
			d, ok := m.profiles[key{facilityID, userID}]
			if !ok {
				d = domain.Doctor{Profile: domain.DefaultProfile()}
			}
			d.UserID, d.FullName, d.Email, d.JoinedAt = e.userID, e.name, e.email, e.joinedAt
			if c, ok := m.creds[userID]; ok {
				if d.STRNumber == "" {
					d.STRNumber = c[0]
				}
				if d.SIPNumber == "" {
					d.SIPNumber = c[1]
				}
			}
			return d, true
		}
	}
	return domain.Doctor{}, false
}

func (m *MemStore) List(_ context.Context, facilityID string, f domain.ListFilter) ([]domain.Doctor, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	q := strings.ToLower(f.Query)
	var out []domain.Doctor
	for _, e := range m.members {
		if e.facilityID != facilityID || e.role != "doctor" {
			continue
		}
		d, _ := m.doctor(facilityID, e.userID)
		switch {
		case q != "" && !strings.Contains(strings.ToLower(d.FullName), q):
		case f.Specialty != "" && d.Specialty != f.Specialty:
		case f.Bookable != nil && d.Bookable != *f.Bookable:
		case f.Cursor != nil && !after(d, *f.Cursor):
		default:
			out = append(out, d)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := strings.ToLower(out[i].FullName), strings.ToLower(out[j].FullName)
		if a != b {
			return a < b
		}
		return out[i].UserID < out[j].UserID
	})
	if len(out) > f.Limit+1 {
		out = out[:f.Limit+1]
	}
	return out, nil
}

func after(d domain.Doctor, c domain.Cursor) bool {
	n := strings.ToLower(d.FullName)
	return n > c.Name || (n == c.Name && d.UserID > c.ID)
}

func (m *MemStore) Get(_ context.Context, facilityID, userID string) (domain.Doctor, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.doctor(facilityID, userID)
	if !ok {
		return domain.Doctor{}, domain.ErrNotFound
	}
	return d, nil
}

func (m *MemStore) Save(_ context.Context, facilityID, userID string, p domain.Profile, at time.Time) (domain.Doctor, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.doctor(facilityID, userID)
	if !ok {
		return domain.Doctor{}, domain.ErrNotFound
	}
	d.Profile, d.UpdatedAt = p, at
	m.profiles[key{facilityID, userID}] = d
	return d, nil
}
