package authtest

import (
	"context"
	"slices"
	"time"

	"github.com/sangmul/medikmu-backend/internal/auth/domain"
)

var _ domain.PhoneStore = (*MemStore)(nil)

func (m *MemStore) UserByPhone(_ context.Context, candidates []string) (domain.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var found *domain.User
	for _, u := range m.users {
		if u.Phone != "" && slices.Contains(candidates, u.Phone) && (found == nil || (u.PhoneVerified && !found.PhoneVerified)) {
			u := u
			found = &u
		}
	}
	if found == nil {
		return domain.User{}, domain.ErrNotFound
	}
	return *found, nil
}

func (m *MemStore) CreatePhoneUser(_ context.Context, u domain.User, _ time.Time) (domain.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range m.users {
		if e.Phone == u.Phone {
			return domain.User{}, domain.ErrPhoneTaken
		}
		if u.Email != "" && e.Email == u.Email {
			return domain.User{}, domain.ErrEmailTaken
		}
	}
	u.ID, u.CreatedAt, u.PhoneVerified, u.Locale = m.nextID(), time.Now(), true, "id"
	u.PasswordHash = ""
	m.users[u.ID] = u
	return u, nil
}

func (m *MemStore) ReleasePhone(_ context.Context, candidates []string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	released := false
	for id, u := range m.users {
		if u.Phone != "" && !u.PhoneVerified && slices.Contains(candidates, u.Phone) {
			u.Phone = ""
			m.users[id] = u
			released = true
		}
	}
	return released, nil
}

func (m *MemStore) MarkPhoneVerified(_ context.Context, userID string, _ time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.users[userID]
	if !ok || u.Phone == "" {
		return domain.ErrNotFound
	}
	u.PhoneVerified = true
	m.users[userID] = u
	return nil
}

func (m *MemStore) OTPByID(_ context.Context, id string) (domain.OTP, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if o, ok := m.otps[id]; ok && o.ConsumedAt == nil {
		return o, nil
	}
	return domain.OTP{}, domain.ErrNotFound
}

func (m *MemStore) CountOTPsByIPSince(_ context.Context, purposes []string, ip string, since time.Time) (int, error) {
	if ip == "" {
		return 0, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, o := range m.otps {
		if o.IP == ip && slices.Contains(purposes, o.Purpose) && !o.CreatedAt.Before(since) {
			n++
		}
	}
	return n, nil
}

func (m *MemStore) SetAvatar(_ context.Context, userID, fileID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	u := m.users[userID]
	u.AvatarFileID = fileID
	m.users[userID] = u
	return nil
}

func (m *MemStore) SetLocale(_ context.Context, userID, locale string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	u := m.users[userID]
	u.Locale = locale
	m.users[userID] = u
	return nil
}

// FakeAvatars is an in-memory domain.AvatarFiles: files in Owned belong to their user.
type FakeAvatars struct{ Owned map[string]string } // fileID -> userID

func (f FakeAvatars) Attach(_ context.Context, userID, fileID string) error {
	if f.Owned[fileID] != userID {
		return domain.ErrFileNotFound
	}
	return nil
}

func (FakeAvatars) URL(_ context.Context, _, fileID string) (string, error) {
	return "https://files.test/" + fileID, nil
}
