// Package linkstest holds an in-memory links store and the shared test of the access rule.
//
// Every patient-facing health endpoint (records, labs, prescriptions, KIA, medications) resolves "which patient records
// may this account read for this family member" through links.Resolver. Their tests build a Memory, add members and
// links, and use it as the Resolver; CheckAccessRule is the contract any Resolver must satisfy.
package linkstest

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/links/domain"
)

// Memory is an in-memory domain.Store.
type Memory struct {
	mu       sync.Mutex
	members  map[string]string // member id -> owner user id
	patients map[string]domain.Candidate
	links    []domain.View
	codes    []code
	attempts []attempt
	seq      int
}

type code struct {
	patientID string
	hash      [32]byte
	expires   time.Time
	used      bool
}

type attempt struct {
	user    string
	at      time.Time
	success bool
}

var _ domain.Store = (*Memory)(nil)
var _ domain.Resolver = (*Resolver)(nil)

// NewMemory returns an empty store.
func NewMemory() *Memory {
	return &Memory{members: map[string]string{}, patients: map[string]domain.Candidate{}}
}

// AddMember registers a family member of a user.
func (m *Memory) AddMember(userID, memberID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.members[memberID] = userID
}

// AddPatient registers a facility record (what a claim looks up).
func (m *Memory) AddPatient(c domain.Candidate) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.patients[c.PatientID] = c
}

func (m *Memory) id() string {
	m.seq++
	return fmt.Sprintf("00000000-0000-4000-8000-%012d", m.seq)
}

// Link adds an active link directly (a fixture shortcut).
func (m *Memory) Link(userID, memberID, patientID string) domain.View {
	v, _ := m.CreateLink(context.Background(), domain.NewLink{FamilyMemberID: memberID, PatientID: patientID, UserID: userID, CreatedVia: domain.ViaClaim, ConsentAt: time.Now()})
	return v
}

// Resolver wraps a Memory as the access rule, the way the real service does.
type Resolver struct{ m *Memory }

// AsResolver returns the access rule over the store.
func (m *Memory) AsResolver() *Resolver { return &Resolver{m} }

// PatientsFor implements domain.Resolver.
func (r *Resolver) PatientsFor(ctx context.Context, userID, memberID string) ([]domain.PatientRef, error) {
	return r.m.ActivePatients(ctx, userID, memberID)
}

func (m *Memory) BeginAttempt(_ context.Context, userID string, now time.Time) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var hour, day, failed int
	for _, a := range m.attempts {
		if a.user != userID {
			continue
		}
		if now.Sub(a.at) < time.Hour {
			hour++
		}
		if now.Sub(a.at) < 24*time.Hour {
			day++
			if !a.success {
				failed++
			}
		}
	}
	switch {
	case failed >= domain.LockoutFailures:
		return 0, &domain.RateLimitedError{RetryAfter: domain.LockoutWindow}
	case hour >= domain.MaxAttemptsPerHour:
		return 0, &domain.RateLimitedError{RetryAfter: time.Hour}
	case day >= domain.MaxAttemptsPerDay:
		return 0, &domain.RateLimitedError{RetryAfter: 24 * time.Hour}
	}
	m.attempts = append(m.attempts, attempt{user: userID, at: now})
	return int64(len(m.attempts)), nil
}

func (m *Memory) MarkVerified(_ context.Context, id int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.attempts[id-1].success = true
	return nil
}

func (m *Memory) FindCandidate(_ context.Context, facilityID, mrn, _ string) (domain.Candidate, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range m.patients {
		if c.FacilityID == facilityID && strings.EqualFold(c.MRN, mrn) {
			return c, nil
		}
	}
	return domain.Candidate{}, domain.ErrLinkNotFound
}

func (m *Memory) CreateLink(_ context.Context, in domain.NewLink) (domain.View, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.patients[in.PatientID]
	if !ok {
		return domain.View{}, domain.ErrPatientNotFound
	}
	if in.CodeHash != nil {
		found := false
		for i := range m.codes {
			c := &m.codes[i]
			if c.patientID == in.PatientID && !c.used && c.expires.After(in.ConsentAt) && string(c.hash[:]) == string(in.CodeHash) {
				c.used, found = true, true
				break
			}
		}
		if !found {
			return domain.View{}, domain.ErrLinkNotFound
		}
	}
	for _, l := range m.links {
		if l.Status != domain.StatusActive {
			continue
		}
		if l.PatientID == in.PatientID {
			return domain.View{}, domain.ErrPatientAlreadyLinked
		}
		if l.FamilyMemberID == in.FamilyMemberID && l.FacilityID == p.FacilityID {
			return domain.View{}, domain.ErrLinkExists
		}
	}
	v := domain.View{Link: domain.Link{ID: m.id(), FamilyMemberID: in.FamilyMemberID, PatientID: in.PatientID, FacilityID: p.FacilityID, UserID: in.UserID,
		Status: domain.StatusActive, CreatedVia: in.CreatedVia, ConsentAt: in.ConsentAt, ConsentVersion: domain.ConsentVersion, CreatedAt: in.ConsentAt},
		FacilityName: "Klinik", MRN: p.MRN}
	m.links = append(m.links, v)
	return v, nil
}

func (m *Memory) OwnsMember(_ context.Context, userID, memberID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.members[memberID] == userID && userID != "", nil
}

func (m *Memory) Links(ctx context.Context, userID, memberID string) ([]domain.View, error) {
	if ok, _ := m.OwnsMember(ctx, userID, memberID); !ok {
		return nil, domain.ErrFamilyMemberNotFound
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []domain.View{}
	for _, l := range m.links {
		if l.FamilyMemberID == memberID && l.Status == domain.StatusActive {
			out = append(out, l)
		}
	}
	slices.Reverse(out)
	return out, nil
}

func (m *Memory) revoke(match func(domain.View) bool, now time.Time) (domain.View, error) {
	for i := range m.links {
		if m.links[i].Status == domain.StatusActive && match(m.links[i]) {
			m.links[i].Status = domain.StatusRevoked
			t := now
			m.links[i].RevokedAt = &t
			return m.links[i], nil
		}
	}
	return domain.View{}, domain.ErrLinkNotFound
}

func (m *Memory) Revoke(_ context.Context, userID, memberID, linkID string, now time.Time) (domain.View, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.revoke(func(l domain.View) bool { return l.ID == linkID && l.FamilyMemberID == memberID && l.UserID == userID }, now)
}

func (m *Memory) RevokeByPatient(_ context.Context, facilityID, patientID, _ string, now time.Time) (domain.View, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.revoke(func(l domain.View) bool { return l.PatientID == patientID && l.FacilityID == facilityID }, now)
}

func (m *Memory) ActivePatients(ctx context.Context, userID, memberID string) ([]domain.PatientRef, error) {
	if ok, _ := m.OwnsMember(ctx, userID, memberID); !ok {
		return nil, domain.ErrFamilyMemberNotFound
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []domain.PatientRef{}
	for _, l := range m.links {
		if l.FamilyMemberID == memberID && l.Status == domain.StatusActive {
			out = append(out, domain.PatientRef{PatientID: l.PatientID, FacilityID: l.FacilityID, MRN: l.MRN})
		}
	}
	return out, nil
}

func (m *Memory) AccountOf(_ context.Context, facilityID, patientID string) (string, string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, l := range m.links {
		if l.Status == domain.StatusActive && l.PatientID == patientID && l.FacilityID == facilityID {
			return l.UserID, l.FamilyMemberID, true, nil
		}
	}
	return "", "", false, nil
}

func (m *Memory) Linked(_ context.Context, facilityID, patientID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, l := range m.links {
		if l.Status == domain.StatusActive && l.PatientID == patientID && l.FacilityID == facilityID {
			return true, nil
		}
	}
	return false, nil
}

func (m *Memory) CreateCode(_ context.Context, facilityID, patientID string, hash []byte, expiresAt time.Time, _ string, _ time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p, ok := m.patients[patientID]; !ok || p.FacilityID != facilityID {
		return domain.ErrPatientNotFound
	}
	for i := range m.codes {
		if m.codes[i].patientID == patientID {
			m.codes[i].used = true
		}
	}
	var h [32]byte
	copy(h[:], hash)
	m.codes = append(m.codes, code{patientID: patientID, hash: h, expires: expiresAt})
	return nil
}

// Hash is how the service stores a clinic code (tests that need a known code seed it through CreateCode).
func Hash(normalized string) []byte { h := sha256.Sum256([]byte(normalized)); return h[:] }

// Fixture is what CheckAccessRule needs from the implementation under test: two accounts, each with a member, a record
// linked to the first account's member, a record that is not linked, and a way to revoke the link.
type Fixture struct {
	Resolver domain.Resolver
	Owner    string // the account that owns Member
	Stranger string // another account
	Member   string // a member of Owner with exactly one active link, to LinkedPatient
	Unlinked string // a second member of Owner with no link
	// LinkedPatient is the patient id Member is linked to.
	LinkedPatient string
	// Revoke ends Member's link (the clinic or the owner unlinks).
	Revoke func(t *testing.T)
}

// CheckAccessRule is the shared test of the access rule: a caller reads patient P only through an active link joining a
// member they own to P; everything else is not found (never forbidden); a revoked link hides the data at once.
func CheckAccessRule(t *testing.T, f Fixture) {
	t.Helper()
	ctx := context.Background()
	got, err := f.Resolver.PatientsFor(ctx, f.Owner, f.Member)
	if err != nil || len(got) != 1 || got[0].PatientID != f.LinkedPatient {
		t.Fatalf("owner, linked member: %+v %v", got, err)
	}
	if got, err := f.Resolver.PatientsFor(ctx, f.Owner, f.Unlinked); err != nil || got == nil || len(got) != 0 {
		t.Errorf("owned member without links is an empty list, not an error: %#v %v", got, err)
	}
	if _, err := f.Resolver.PatientsFor(ctx, f.Stranger, f.Member); !errors.Is(err, domain.ErrFamilyMemberNotFound) {
		t.Errorf("another account's member must be not found: %v", err)
	}
	if _, err := f.Resolver.PatientsFor(ctx, f.Owner, "00000000-0000-4000-8000-000000000000"); !errors.Is(err, domain.ErrFamilyMemberNotFound) {
		t.Errorf("unknown member: %v", err)
	}
	if _, err := f.Resolver.PatientsFor(ctx, "", f.Member); !errors.Is(err, domain.ErrFamilyMemberNotFound) {
		t.Errorf("no account: %v", err)
	}
	if _, err := f.Resolver.PatientsFor(ctx, f.Owner, "not-a-uuid"); !errors.Is(err, domain.ErrFamilyMemberNotFound) {
		t.Errorf("malformed member id: %v", err)
	}
	f.Revoke(t)
	if got, err := f.Resolver.PatientsFor(ctx, f.Owner, f.Member); err != nil || len(got) != 0 {
		t.Errorf("after unlinking the data must disappear at once: %+v %v", got, err)
	}
}
