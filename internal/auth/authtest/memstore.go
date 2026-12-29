// Package authtest provides an in-memory domain.Store for tests of the auth module.
package authtest

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/sangmul/medikmu-backend/internal/auth/domain"
)

// MemStore is a goroutine-safe in-memory implementation of domain.Store.
type MemStore struct {
	mu          sync.Mutex
	seq         int
	users       map[string]domain.User // by id
	memberships map[string][]domain.Membership
	tokens      map[string]domain.RefreshToken // by id
	otps        map[string]domain.OTP          // by id
	failures    map[string]int
	locks       map[string]time.Time
	events      []domain.AuthEvent
	sec         secData
	tf          tfData
}

// NewMemStore returns an empty store.
func NewMemStore() *MemStore {
	return &MemStore{
		users:       map[string]domain.User{},
		memberships: map[string][]domain.Membership{},
		tokens:      map[string]domain.RefreshToken{},
		otps:        map[string]domain.OTP{},
		failures:    map[string]int{},
		locks:       map[string]time.Time{},
	}
}

func (m *MemStore) nextID() string {
	m.seq++
	return fmt.Sprintf("id-%d", m.seq)
}

// AddMembership grants a user a role in a facility (test setup helper).
func (m *MemStore) AddMembership(userID, facilityID, role string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.memberships[userID] = append(m.memberships[userID], domain.Membership{FacilityID: facilityID, Role: role})
}

// RemoveMembership revokes a user's role in a facility (test setup helper).
func (m *MemStore) RemoveMembership(userID, facilityID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	kept := m.memberships[userID][:0:0]
	for _, ms := range m.memberships[userID] {
		if ms.FacilityID != facilityID {
			kept = append(kept, ms)
		}
	}
	m.memberships[userID] = kept
}

// TokenCount returns the number of stored refresh tokens (test helper).
func (m *MemStore) TokenCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.tokens)
}

// RevokedCount returns how many stored refresh tokens are revoked (test helper).
func (m *MemStore) RevokedCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, t := range m.tokens {
		if t.RevokedAt != nil {
			n++
		}
	}
	return n
}

func (m *MemStore) CreateUser(_ context.Context, u domain.User) (domain.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range m.users {
		if u.Email != "" && e.Email == u.Email {
			return domain.User{}, domain.ErrEmailTaken
		}
		if u.Phone != "" && e.Phone == u.Phone {
			return domain.User{}, domain.ErrPhoneTaken
		}
	}
	u.ID = m.nextID()
	u.CreatedAt = time.Now()
	if u.Locale == "" {
		u.Locale = "id"
	}
	m.users[u.ID] = u
	return u, nil
}

func (m *MemStore) UserByEmail(_ context.Context, email string) (domain.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, u := range m.users {
		if email != "" && u.Email == email {
			return u, nil
		}
	}
	return domain.User{}, domain.ErrNotFound
}

func (m *MemStore) UserByID(_ context.Context, id string) (domain.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if u, ok := m.users[id]; ok {
		return u, nil
	}
	return domain.User{}, domain.ErrNotFound
}

func (m *MemStore) UpdateProfile(_ context.Context, userID, fullName, phone string) (domain.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.users[userID]
	if !ok {
		return domain.User{}, domain.ErrNotFound
	}
	if phone != "" {
		for id, e := range m.users {
			if id != userID && e.Phone == phone {
				return domain.User{}, domain.ErrPhoneTaken
			}
		}
	}
	if u.Phone != phone {
		u.PhoneVerified = false
	}
	u.FullName, u.Phone = fullName, phone
	m.users[userID] = u
	return u, nil
}

func (m *MemStore) Memberships(_ context.Context, userID string) ([]domain.Membership, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]domain.Membership(nil), m.memberships[userID]...), nil
}

func (m *MemStore) InsertRefreshToken(_ context.Context, t domain.RefreshToken) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	t.ID = m.nextID()
	m.tokens[t.ID] = t
	return nil
}

func (m *MemStore) RefreshTokenByHash(_ context.Context, hash string) (domain.RefreshToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range m.tokens {
		if t.TokenHash == hash {
			return t, nil
		}
	}
	return domain.RefreshToken{}, domain.ErrNotFound
}

func (m *MemStore) MarkRefreshTokenUsed(_ context.Context, id string, at time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tokens[id]
	if !ok || t.UsedAt != nil {
		return false, nil
	}
	t.UsedAt = &at
	m.tokens[id] = t
	return true, nil
}

func (m *MemStore) RevokeFamily(_ context.Context, familyID string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, t := range m.tokens {
		if t.FamilyID == familyID && t.RevokedAt == nil {
			t.RevokedAt = &at
			m.tokens[id] = t
		}
	}
	return nil
}

// Events returns the recorded auth events (test helper).
func (m *MemStore) Events() []domain.AuthEvent {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]domain.AuthEvent(nil), m.events...)
}

// ActiveFamilies returns how many distinct refresh-token families have an unrevoked token (test helper).
func (m *MemStore) ActiveFamilies(userID string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	seen := map[string]bool{}
	for _, t := range m.tokens {
		if t.UserID == userID && t.RevokedAt == nil {
			seen[t.FamilyID] = true
		}
	}
	return len(seen)
}

// OTPs returns every stored OTP row (test helper).
func (m *MemStore) OTPs() []domain.OTP {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]domain.OTP, 0, len(m.otps))
	for _, o := range m.otps {
		out = append(out, o)
	}
	return out
}

func (m *MemStore) RevokeUserSessions(_ context.Context, userID, exceptFamily string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, t := range m.tokens {
		if t.UserID == userID && t.RevokedAt == nil && (exceptFamily == "" || t.FamilyID != exceptFamily) {
			t.RevokedAt = &at
			m.tokens[id] = t
		}
	}
	return nil
}

func (m *MemStore) SetPassword(_ context.Context, userID, hash string) error {
	m.mu.Lock()
	m.sec.passwordChanged(userID)
	defer m.mu.Unlock()
	u, ok := m.users[userID]
	if !ok {
		return domain.ErrNotFound
	}
	u.PasswordHash = hash
	m.users[userID] = u
	return nil
}

func (m *MemStore) MarkEmailVerified(_ context.Context, userID string, _ time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.users[userID]
	if !ok {
		return domain.ErrNotFound
	}
	u.EmailVerified = true
	m.users[userID] = u
	return nil
}

func (m *MemStore) ChangeEmail(_ context.Context, userID, email string, _ time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.users[userID]
	if !ok {
		return domain.ErrNotFound
	}
	for id, e := range m.users {
		if id != userID && e.Email == email {
			return domain.ErrEmailTaken
		}
	}
	u.Email, u.EmailVerified = email, true
	m.users[userID] = u
	return nil
}

func (m *MemStore) CreateOTP(_ context.Context, o domain.OTP, at time.Time) (domain.OTP, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, e := range m.otps {
		if e.ConsumedAt == nil && e.Purpose == o.Purpose && (e.Target == o.Target || (o.UserID != "" && e.UserID == o.UserID)) {
			e.ConsumedAt = &at
			m.otps[id] = e
		}
	}
	o.ID, o.CreatedAt, o.Attempts, o.ConsumedAt = m.nextID(), at, 0, nil
	m.otps[o.ID] = o
	return o, nil
}

func (m *MemStore) findOTP(match func(domain.OTP) bool) (domain.OTP, error) {
	for _, o := range m.otps {
		if o.ConsumedAt == nil && match(o) {
			return o, nil
		}
	}
	return domain.OTP{}, domain.ErrNotFound
}

func (m *MemStore) ActiveOTPByTarget(_ context.Context, purpose, target string) (domain.OTP, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.findOTP(func(o domain.OTP) bool { return o.Purpose == purpose && o.Target == target })
}

func (m *MemStore) ActiveOTPByUser(_ context.Context, userID, purpose string) (domain.OTP, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.findOTP(func(o domain.OTP) bool { return o.Purpose == purpose && o.UserID == userID })
}

func (m *MemStore) AddOTPAttempt(_ context.Context, id string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.otps[id]
	if !ok {
		return 0, domain.ErrNotFound
	}
	o.Attempts++
	m.otps[id] = o
	return o.Attempts, nil
}

func (m *MemStore) ConsumeOTP(_ context.Context, id string, at time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.otps[id]
	if !ok || o.ConsumedAt != nil {
		return false, nil
	}
	o.ConsumedAt = &at
	m.otps[id] = o
	return true, nil
}

func (m *MemStore) CountOTPsSince(_ context.Context, purpose, target string, since time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, o := range m.otps {
		if o.Purpose == purpose && o.Target == target && !o.CreatedAt.Before(since) {
			n++
		}
	}
	return n, nil
}

func (m *MemStore) LastOTPAt(_ context.Context, purpose, target string) (time.Time, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var last time.Time
	for _, o := range m.otps {
		if o.Purpose == purpose && o.Target == target && o.CreatedAt.After(last) {
			last = o.CreatedAt
		}
	}
	return last, nil
}

func (m *MemStore) Throttle(_ context.Context, keyHash string) (time.Time, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.locks[keyHash], nil
}

func (m *MemStore) RecordLoginFailure(_ context.Context, keyHash string, now time.Time) (time.Time, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.failures[keyHash]++
	if d := domain.LockDuration(m.failures[keyHash]); d > 0 {
		m.locks[keyHash] = now.Add(d)
	} else {
		delete(m.locks, keyHash)
	}
	return m.locks[keyHash], nil
}

func (m *MemStore) ResetThrottle(_ context.Context, keyHash string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.failures, keyHash)
	delete(m.locks, keyHash)
	return nil
}

func (m *MemStore) InsertAuthEvent(_ context.Context, e domain.AuthEvent) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = append(m.events, e)
	return nil
}
