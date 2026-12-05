// Package settingstest provides an in-memory domain.Store for tests of the settings module.
package settingstest

import (
	"context"
	"sync"
	"time"

	"github.com/sangmul/medikmu-backend/internal/settings/domain"
)

type conn struct {
	connected bool
	at        *time.Time
}

type callKey struct{ user, facility string }
type connKey struct{ facility, user, key string }

// MemStore is a goroutine-safe in-memory domain.Store with the same rules as Postgres.
type MemStore struct {
	mu       sync.Mutex
	profiles map[string]domain.Practitioner
	calls    map[callKey]domain.CallSettings
	conns    map[connKey]conn
}

// NewMemStore returns an empty store.
func NewMemStore() *MemStore {
	return &MemStore{profiles: map[string]domain.Practitioner{}, calls: map[callKey]domain.CallSettings{}, conns: map[connKey]conn{}}
}

// Practitioner implements domain.Store.
func (m *MemStore) Practitioner(_ context.Context, userID string) (domain.Practitioner, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.profiles[userID], nil
}

// Verify marks a person's licence as verified (test helper; there is no endpoint for it yet).
func (m *MemStore) Verify(userID string, at time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.profiles[userID]
	p.LicenceVerifiedAt = &at
	m.profiles[userID] = p
}

// SavePractitioner implements domain.Store.
func (m *MemStore) SavePractitioner(_ context.Context, userID string, u domain.ProfileUpdate) (domain.Practitioner, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur := m.profiles[userID]
	next := u.Credentials.Apply(cur.Credentials)
	changed := domain.NumbersChanged(cur.Credentials, next)
	cur.Specialty, cur.Title, cur.Bio, cur.Credentials = u.Specialty, u.Title, u.Bio, next
	if u.Photo.Set {
		cur.PhotoFileID = u.Photo.Value
	}
	if changed {
		cur.LicenceVerifiedAt = nil
	}
	m.profiles[userID] = cur
	return cur, changed, nil
}

// CallSettings implements domain.Store.
func (m *MemStore) CallSettings(_ context.Context, userID, facilityID string) (domain.CallSettings, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.calls[callKey{userID, facilityID}]
	return s, ok, nil
}

// SaveCallSettings implements domain.Store.
func (m *MemStore) SaveCallSettings(_ context.Context, userID, facilityID string, s domain.CallSettings) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls[callKey{userID, facilityID}] = s
	return nil
}

// DeleteCallSettings implements domain.Store.
func (m *MemStore) DeleteCallSettings(_ context.Context, userID, facilityID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.calls, callKey{userID, facilityID})
	return nil
}

// Connections implements domain.Store.
func (m *MemStore) Connections(_ context.Context, facilityID, userID string) ([]domain.Connection, []domain.Connection, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var facility, user []domain.Connection
	for k, c := range m.conns {
		if k.facility != facilityID {
			continue
		}
		item := domain.Connection{Key: k.key, Connected: c.connected, ConnectedAt: c.at}
		switch k.user {
		case "":
			facility = append(facility, item)
		case userID:
			user = append(user, item)
		}
	}
	return facility, user, nil
}

// SetConnection implements domain.Store.
func (m *MemStore) SetConnection(_ context.Context, facilityID, userID, key string, connected bool, _ string, at time.Time) (domain.Connection, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := connKey{facilityID, userID, key}
	cur := m.conns[k]
	switch {
	case !connected:
		cur = conn{}
	case !cur.connected:
		cur = conn{connected: true, at: &at}
	}
	m.conns[k] = cur
	return domain.Connection{Key: key, Connected: cur.connected, ConnectedAt: cur.at}, nil
}
