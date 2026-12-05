// Package notifytest provides an in-memory domain.Store with the same rules as Postgres, for service and handler tests.
package notifytest

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/sangmul/medikmu-backend/internal/notifications/domain"
)

// MemStore is a goroutine-safe in-memory store. Clock drives created_at and read_at.
type MemStore struct {
	mu      sync.Mutex
	seq     int
	Clock   func() time.Time
	notes   []domain.Notification
	staff   map[string]domain.StaffPrefs
	patient map[string]domain.PatientPrefs
	devices []domain.Device
	emails  map[string]string
	members map[string]bool // user|facility
}

// NewMemStore returns an empty store.
func NewMemStore() *MemStore {
	return &MemStore{Clock: time.Now, staff: map[string]domain.StaffPrefs{}, patient: map[string]domain.PatientPrefs{},
		emails: map[string]string{}, members: map[string]bool{}}
}

func (m *MemStore) id(prefix string) string {
	m.seq++
	return fmt.Sprintf("%s0000000-0000-4000-8000-%012d", prefix, m.seq)
}

// SetEmail registers a recipient e-mail (test setup).
func (m *MemStore) SetEmail(userID, email string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.emails[userID] = email
}

// SetMember makes the user a member of the facility, or removes them (test setup).
func (m *MemStore) SetMember(userID, facilityID string, member bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.members[userID+"|"+facilityID] = member
}

func (m *MemStore) visible(n domain.Notification, sc domain.Scope, since time.Time) bool {
	if n.UserID != sc.UserID || n.CreatedAt.Before(since) {
		return false
	}
	if sc.FacilityID == "" {
		return n.FacilityID == ""
	}
	return n.FacilityID == sc.FacilityID && m.members[n.UserID+"|"+n.FacilityID]
}

func (m *MemStore) Upsert(_ context.Context, n domain.Notification) (domain.Notification, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.Clock().UTC()
	if n.DedupeKey != "" {
		for i, e := range m.notes {
			if e.UserID == n.UserID && e.DedupeKey == n.DedupeKey {
				n.ID, n.ReadAt, n.CreatedAt = e.ID, nil, now
				m.notes[i] = n
				return n, nil
			}
		}
	}
	n.ID, n.CreatedAt = m.id("d"), now
	m.notes = append(m.notes, n)
	return n, nil
}

func (m *MemStore) List(_ context.Context, sc domain.Scope, f domain.ListFilter, after *domain.Cursor, limit int) ([]domain.Notification, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []domain.Notification
	for _, n := range m.notes {
		if !m.visible(n, sc, f.Since) || (f.UnreadOnly && n.ReadAt != nil) || (f.Kind != "" && n.Kind != f.Kind) {
			continue
		}
		if after != nil && !n.CreatedAt.Before(after.At) && (!n.CreatedAt.Equal(after.At) || n.ID >= after.ID) {
			continue
		}
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID > out[j].ID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *MemStore) UnreadCount(_ context.Context, sc domain.Scope, since time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := 0
	for _, n := range m.notes {
		if m.visible(n, sc, since) && n.ReadAt == nil {
			c++
		}
	}
	return c, nil
}

func (m *MemStore) MarkRead(_ context.Context, sc domain.Scope, ids []string, all bool, since time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	want := map[string]bool{}
	for _, id := range ids {
		want[id] = true
	}
	now, c := m.Clock().UTC(), 0
	for i, n := range m.notes {
		if m.visible(n, sc, since) && n.ReadAt == nil && (all || want[n.ID]) {
			m.notes[i].ReadAt = &now
			c++
		}
	}
	return c, nil
}

func (m *MemStore) Purge(_ context.Context, before time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	kept := m.notes[:0]
	removed := 0
	for _, n := range m.notes {
		if n.CreatedAt.Before(before) {
			removed++
			continue
		}
		kept = append(kept, n)
	}
	m.notes = kept
	return removed, nil
}

func (m *MemStore) StaffPrefs(_ context.Context, userID string) (domain.StaffPrefs, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.staff[userID]
	return p, ok, nil
}

func (m *MemStore) SaveStaffPrefs(_ context.Context, userID string, p domain.StaffPrefs) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.staff[userID] = p
	return nil
}

func (m *MemStore) PatientPrefs(_ context.Context, userID string) (domain.PatientPrefs, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.patient[userID]
	return p, ok, nil
}

func (m *MemStore) SavePatientPrefs(_ context.Context, userID string, p domain.PatientPrefs) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.patient[userID] = p
	return nil
}

func (m *MemStore) UpsertDevice(_ context.Context, d domain.Device) (domain.Device, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.Clock().UTC()
	kept := m.devices[:0]
	for _, e := range m.devices {
		// The token moves: drop it from any other user or device.
		if e.Token == d.Token && (e.UserID != d.UserID || e.DeviceID != d.DeviceID) {
			continue
		}
		kept = append(kept, e)
	}
	m.devices = kept
	for i, e := range m.devices {
		if e.UserID == d.UserID && ((d.DeviceID != "" && e.DeviceID == d.DeviceID) || (d.DeviceID == "" && e.Token == d.Token)) {
			d.ID, d.CreatedAt, d.UpdatedAt = e.ID, e.CreatedAt, now
			m.devices[i] = d
			return d, false, nil
		}
	}
	d.ID, d.CreatedAt, d.UpdatedAt = m.id("e"), now, now
	m.devices = append(m.devices, d)
	return d, true, nil
}

func (m *MemStore) DeleteDevice(_ context.Context, userID, idOrDeviceID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	kept := m.devices[:0]
	for _, e := range m.devices {
		if e.UserID == userID && (e.ID == idOrDeviceID || e.DeviceID == idOrDeviceID) {
			continue
		}
		kept = append(kept, e)
	}
	m.devices = kept
	return nil
}

func (m *MemStore) Devices(_ context.Context, userID string) ([]domain.Device, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []domain.Device
	for _, e := range m.devices {
		if e.UserID == userID {
			out = append(out, e)
		}
	}
	return out, nil
}

func (m *MemStore) RemoveToken(_ context.Context, token string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	kept := m.devices[:0]
	for _, e := range m.devices {
		if e.Token != token {
			kept = append(kept, e)
		}
	}
	m.devices = kept
	return nil
}

func (m *MemStore) RecipientEmail(_ context.Context, userID string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.emails[userID], nil
}
