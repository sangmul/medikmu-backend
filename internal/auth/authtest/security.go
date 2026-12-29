package authtest

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/sangmul/medikmu-backend/internal/auth/domain"
)

type pinRow struct {
	hash        string
	failures    int
	window      *time.Time
	lockedUntil time.Time
}

type signingToken struct {
	userID  string
	expires time.Time
	used    bool
}

type secData struct {
	sessions map[string]domain.Session
	touched  map[string]time.Time
	prefs    map[string]domain.SecurityPrefs
	pins     map[string]*pinRow
	tokens   map[string]signingToken
	changed  map[string]time.Time
	twoStep  map[string]bool
}

func (d *secData) init() {
	if d.sessions == nil {
		d.sessions, d.touched = map[string]domain.Session{}, map[string]time.Time{}
		d.prefs, d.pins, d.tokens = map[string]domain.SecurityPrefs{}, map[string]*pinRow{}, map[string]signingToken{}
		d.changed, d.twoStep = map[string]time.Time{}, map[string]bool{}
	}
}

func (d *secData) passwordChanged(userID string) {
	d.init()
	d.changed[userID] = time.Now().UTC()
}

// SetTwoStep marks two-step verification on or off (test helper for the read-only flag).
func (m *MemStore) SetTwoStep(userID string, on bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sec.init()
	m.sec.twoStep[userID] = on
}

// SigningTokenCount returns how many signing tokens are stored (test helper).
func (m *MemStore) SigningTokenCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sec.tokens)
}

func (m *MemStore) CreateSession(_ context.Context, s domain.Session) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sec.init()
	s.LastActiveAt = s.CreatedAt
	if _, ok := m.sec.sessions[s.ID]; !ok {
		m.sec.sessions[s.ID] = s
	}
	return nil
}

func (m *MemStore) TouchSession(_ context.Context, id string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sec.init()
	if s, ok := m.sec.sessions[id]; ok && s.LastActiveAt.Before(at.Add(-time.Minute)) {
		s.LastActiveAt = at
		m.sec.sessions[id] = s
	}
	return nil
}

// live reports whether the family still holds an unused, unrevoked, unexpired refresh token.
func (m *MemStore) live(familyID string, now time.Time) bool {
	for _, t := range m.tokens {
		if t.FamilyID == familyID && t.UsedAt == nil && t.RevokedAt == nil && t.ExpiresAt.After(now) {
			return true
		}
	}
	return false
}

func (m *MemStore) familyFacility(familyID string) string {
	facility := ""
	for _, t := range m.tokens {
		if t.FamilyID == familyID && t.UsedAt == nil {
			facility = t.FacilityID
		}
	}
	return facility
}

func (m *MemStore) ActiveSessions(_ context.Context, userID string, now time.Time) ([]domain.Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sec.init()
	var out []domain.Session
	for _, s := range m.sec.sessions {
		if s.UserID == userID && m.live(s.ID, now) {
			s.FacilityID = m.familyFacility(s.ID)
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].LastActiveAt.Equal(out[j].LastActiveAt) {
			return out[i].LastActiveAt.After(out[j].LastActiveAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (m *MemStore) RevokeSession(_ context.Context, userID, id string, at time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.live(id, at) {
		return false, nil
	}
	found := false
	for tid, t := range m.tokens {
		if t.FamilyID == id && t.UserID == userID && t.RevokedAt == nil {
			t.RevokedAt = &at
			m.tokens[tid] = t
			found = true
		}
	}
	return found, nil
}

func (m *MemStore) RevokeOtherSessions(_ context.Context, userID, keep string, at time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	families := map[string]bool{}
	for _, t := range m.tokens {
		if t.UserID == userID && t.FamilyID != keep && t.RevokedAt == nil && m.live(t.FamilyID, at) {
			families[t.FamilyID] = true
		}
	}
	for tid, t := range m.tokens {
		if families[t.FamilyID] && t.UserID == userID && t.RevokedAt == nil {
			t.RevokedAt = &at
			m.tokens[tid] = t
		}
	}
	return len(families), nil
}

func (m *MemStore) AuthEvents(_ context.Context, userID string, kinds []string, after *domain.EventCursor, limit int) ([]domain.ActivityEvent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	want := map[string]bool{}
	for _, k := range kinds {
		want[k] = true
	}
	var out []domain.ActivityEvent
	for i, e := range m.events {
		if e.UserID != userID || !want[e.Kind] {
			continue
		}
		ev := domain.ActivityEvent{ID: fmt.Sprintf("ev-%06d", i), Kind: e.Kind, UserAgent: e.UserAgent, At: e.At}
		if after != nil && !ev.At.Before(after.At) && (!ev.At.Equal(after.At) || ev.ID >= after.ID) {
			continue
		}
		out = append(out, ev)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].At.Equal(out[j].At) {
			return out[i].At.After(out[j].At)
		}
		return out[i].ID > out[j].ID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *MemStore) LatestFailedSignIn(ctx context.Context, userID string, since time.Time) (*domain.ActivityEvent, error) {
	evs, _ := m.AuthEvents(ctx, userID, []string{domain.EventSignInFailed}, nil, 1000)
	if len(evs) == 0 || evs[0].At.Before(since) {
		return nil, nil
	}
	return &evs[0], nil
}

func (m *MemStore) PurgeSecurity(_ context.Context, before, _ time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	kept, removed := m.events[:0], 0
	for _, e := range m.events {
		if e.At.Before(before) {
			removed++
			continue
		}
		kept = append(kept, e)
	}
	m.events = kept
	return removed, nil
}

func (m *MemStore) Security(_ context.Context, userID string) (domain.SecurityState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sec.init()
	st := domain.SecurityState{SecurityPrefs: domain.DefaultSecurityPrefs()}
	if p, ok := m.sec.prefs[userID]; ok {
		st.SecurityPrefs = p
	}
	if row := m.sec.pins[userID]; row != nil {
		st.SigningPinSet = row.hash != ""
	}
	if t, ok := m.sec.changed[userID]; ok {
		st.PasswordChangedAt = &t
	}
	st.TwoStepEnabled = m.sec.twoStep[userID]
	return st, nil
}

func (m *MemStore) SaveSecurityPrefs(_ context.Context, userID string, p domain.SecurityPrefs) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sec.init()
	m.sec.prefs[userID] = p
	return nil
}

func (m *MemStore) pin(userID string) *pinRow {
	m.sec.init()
	if m.sec.pins[userID] == nil {
		m.sec.pins[userID] = &pinRow{}
	}
	return m.sec.pins[userID]
}

func (m *MemStore) PinState(_ context.Context, userID string) (domain.PinState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	row := m.pin(userID)
	return domain.PinState{Hash: row.hash, LockedUntil: row.lockedUntil}, nil
}

func (m *MemStore) SetSigningPin(_ context.Context, userID, hash string, _ time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	row := m.pin(userID)
	row.hash, row.failures, row.window, row.lockedUntil = hash, 0, nil, time.Time{}
	for h, t := range m.sec.tokens {
		if t.userID == userID {
			delete(m.sec.tokens, h)
		}
	}
	return nil
}

func (m *MemStore) BeginPinAttempt(_ context.Context, userID string, now time.Time) (time.Time, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	row := m.pin(userID)
	if row.lockedUntil.After(now) {
		return row.lockedUntil, nil
	}
	if row.window == nil || now.Sub(*row.window) > domain.PinFailureWindow {
		row.failures, row.window = 0, &now
	}
	if row.failures >= domain.PinMaxFailures {
		row.lockedUntil = now.Add(domain.PinLockDuration)
		row.failures, row.window = 0, nil
		return row.lockedUntil, nil
	}
	row.failures++
	return time.Time{}, nil
}

func (m *MemStore) ResetPinFailures(_ context.Context, userID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	row := m.pin(userID)
	row.failures, row.window = 0, nil
	return nil
}

func (m *MemStore) CreateSigningToken(_ context.Context, userID, tokenHash string, expires time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sec.init()
	m.sec.tokens[tokenHash] = signingToken{userID: userID, expires: expires}
	return nil
}

func (m *MemStore) ConsumeSigningToken(_ context.Context, userID, tokenHash string, now time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sec.init()
	t, ok := m.sec.tokens[tokenHash]
	if !ok || t.userID != userID || t.used || !t.expires.After(now) {
		return false, nil
	}
	t.used = true
	m.sec.tokens[tokenHash] = t
	return true, nil
}
