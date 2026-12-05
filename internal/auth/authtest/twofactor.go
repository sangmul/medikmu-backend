package authtest

import (
	"context"
	"time"

	"github.com/sangmul/medikmu-backend/internal/auth/domain"
)

type totpRow struct {
	rec   domain.TOTPRecord
	codes map[string]bool // hash -> used
}

type challengeRow struct {
	userID   string
	attempts int
	expires  time.Time
	used     bool
}

type tfData struct {
	totp       map[string]*totpRow
	challenges map[string]*challengeRow
	devices    map[string]struct {
		userID  string
		expires time.Time
	}
}

func (d *tfData) init() {
	if d.totp == nil {
		d.totp, d.challenges = map[string]*totpRow{}, map[string]*challengeRow{}
		d.devices = map[string]struct {
			userID  string
			expires time.Time
		}{}
	}
}

// SaveTOTPSetup implements domain.TwoFactorStore.
func (m *MemStore) SaveTOTPSetup(_ context.Context, userID string, secret []byte, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tf.init()
	if r, ok := m.tf.totp[userID]; ok && !r.rec.Pending {
		return domain.ErrTwoStepAlreadyEnabled
	}
	m.tf.totp[userID] = &totpRow{rec: domain.TOTPRecord{Secret: secret, Pending: true, CreatedAt: at}, codes: map[string]bool{}}
	return nil
}

// TOTP implements domain.TwoFactorStore.
func (m *MemStore) TOTP(_ context.Context, userID string) (domain.TOTPRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tf.init()
	if r, ok := m.tf.totp[userID]; ok {
		return r.rec, nil
	}
	return domain.TOTPRecord{}, domain.ErrNotFound
}

// EnableTOTP implements domain.TwoFactorStore.
func (m *MemStore) EnableTOTP(_ context.Context, userID string, step int64, hashes []string, at time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tf.init()
	r, ok := m.tf.totp[userID]
	if !ok || !r.rec.Pending {
		return false, nil
	}
	r.rec.Pending, r.rec.EnabledAt, r.rec.LastUsedStep = false, &at, step
	r.codes = map[string]bool{}
	for _, h := range hashes {
		r.codes[h] = false
	}
	m.sec.init()
	m.sec.twoStep[userID] = true
	return true, nil
}

// DisableTOTP implements domain.TwoFactorStore.
func (m *MemStore) DisableTOTP(_ context.Context, userID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tf.init()
	delete(m.tf.totp, userID)
	for h, d := range m.tf.devices {
		if d.userID == userID {
			delete(m.tf.devices, h)
		}
	}
	for h, c := range m.tf.challenges {
		if c.userID == userID {
			delete(m.tf.challenges, h)
		}
	}
	m.sec.init()
	m.sec.twoStep[userID] = false
	return nil
}

// UseTOTPStep implements domain.TwoFactorStore.
func (m *MemStore) UseTOTPStep(_ context.Context, userID string, step int64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tf.init()
	r, ok := m.tf.totp[userID]
	if !ok || r.rec.Pending || r.rec.LastUsedStep >= step {
		return false, nil
	}
	r.rec.LastUsedStep = step
	return true, nil
}

// ReplaceBackupCodes implements domain.TwoFactorStore.
func (m *MemStore) ReplaceBackupCodes(_ context.Context, userID string, hashes []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tf.init()
	r, ok := m.tf.totp[userID]
	if !ok {
		return domain.ErrNotFound
	}
	r.codes = map[string]bool{}
	for _, h := range hashes {
		r.codes[h] = false
	}
	return nil
}

// BackupCodesRemaining implements domain.TwoFactorStore.
func (m *MemStore) BackupCodesRemaining(_ context.Context, userID string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tf.init()
	n := 0
	if r, ok := m.tf.totp[userID]; ok {
		for _, used := range r.codes {
			if !used {
				n++
			}
		}
	}
	return n, nil
}

// ConsumeBackupCode implements domain.TwoFactorStore.
func (m *MemStore) ConsumeBackupCode(_ context.Context, userID, hash string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tf.init()
	r, ok := m.tf.totp[userID]
	if !ok {
		return false, nil
	}
	if used, exists := r.codes[hash]; !exists || used {
		return false, nil
	}
	r.codes[hash] = true
	return true, nil
}

// CreateChallenge implements domain.TwoFactorStore.
func (m *MemStore) CreateChallenge(_ context.Context, userID, tokenHash string, expires time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tf.init()
	m.tf.challenges[tokenHash] = &challengeRow{userID: userID, expires: expires}
	return nil
}

// ChallengeByHash implements domain.TwoFactorStore.
func (m *MemStore) ChallengeByHash(_ context.Context, tokenHash string, now time.Time) (domain.Challenge, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tf.init()
	c, ok := m.tf.challenges[tokenHash]
	if !ok || c.used || !c.expires.After(now) {
		return domain.Challenge{}, domain.ErrChallengeExpired
	}
	return domain.Challenge{UserID: c.userID, Attempts: c.attempts}, nil
}

// AddChallengeAttempt implements domain.TwoFactorStore.
func (m *MemStore) AddChallengeAttempt(_ context.Context, tokenHash string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tf.init()
	c, ok := m.tf.challenges[tokenHash]
	if !ok {
		return 0, domain.ErrChallengeExpired
	}
	c.attempts++
	return c.attempts, nil
}

// ConsumeChallenge implements domain.TwoFactorStore.
func (m *MemStore) ConsumeChallenge(_ context.Context, tokenHash string, now time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tf.init()
	c, ok := m.tf.challenges[tokenHash]
	if !ok || c.used || !c.expires.After(now) {
		return false, nil
	}
	c.used = true
	return true, nil
}

// CreateTrustedDevice implements domain.TwoFactorStore.
func (m *MemStore) CreateTrustedDevice(_ context.Context, userID, tokenHash string, expires time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tf.init()
	m.tf.devices[tokenHash] = struct {
		userID  string
		expires time.Time
	}{userID, expires}
	return nil
}

// IsTrustedDevice implements domain.TwoFactorStore.
func (m *MemStore) IsTrustedDevice(_ context.Context, userID, tokenHash string, now time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tf.init()
	d, ok := m.tf.devices[tokenHash]
	return ok && d.userID == userID && d.expires.After(now), nil
}

// PurgeTwoFactor implements domain.TwoFactorStore.
func (m *MemStore) PurgeTwoFactor(_ context.Context, now time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tf.init()
	n := 0
	for h, d := range m.tf.devices {
		if !d.expires.After(now) {
			delete(m.tf.devices, h)
			n++
		}
	}
	return n, nil
}
