// Package filestest provides an in-memory domain.Store and object store for tests of the files module.
package filestest

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/sangmul/medikmu-backend/internal/files/domain"
)

// MemStore is a goroutine-safe in-memory domain.Store with the same rules as Postgres.
type MemStore struct {
	mu    sync.Mutex
	seq   int
	files map[string]domain.File
	now   func() time.Time
}

// NewMemStore returns an empty store. now stamps created_at (tests control it).
func NewMemStore(now func() time.Time) *MemStore {
	return &MemStore{files: map[string]domain.File{}, now: now}
}

func (m *MemStore) Insert(_ context.Context, f domain.File) (domain.File, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seq++
	f.ID = fmt.Sprintf("00000000-0000-4000-8000-%012d", m.seq)
	f.CreatedAt = m.now()
	m.files[f.ID] = f
	return f, nil
}

func (m *MemStore) ByID(_ context.Context, id string) (domain.File, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if f, ok := m.files[id]; ok {
		return f, nil
	}
	return domain.File{}, domain.ErrNotFound
}

func (m *MemStore) MarkReady(_ context.Context, id string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.files[id]
	if !ok || f.Status != domain.StatusPending {
		return false, nil
	}
	f.Status = domain.StatusReady
	m.files[id] = f
	return true, nil
}

func (m *MemStore) MarkDeleted(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if f, ok := m.files[id]; ok {
		f.Status = domain.StatusDeleted
		m.files[id] = f
	}
	return nil
}

func (m *MemStore) Attach(_ context.Context, id, ownerUserID, attachedType, attachedID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.files[id]
	if !ok || f.OwnerUserID != ownerUserID || f.Status != domain.StatusReady || f.Attached() {
		return domain.ErrAlreadyAttached
	}
	f.AttachedToType, f.AttachedToID = attachedType, attachedID
	m.files[id] = f
	return nil
}

func (m *MemStore) attachable(ownerUserID, facilityID, purpose string, fileIDs []string) error {
	for _, id := range fileIDs {
		f, ok := m.files[id]
		sameFacility := f.FacilityID == "" || f.FacilityID == facilityID
		if !ok || f.OwnerUserID != ownerUserID || f.Purpose != purpose || f.Status != domain.StatusReady || f.AttachedToType != "" || !sameFacility {
			return domain.ErrNotFound
		}
	}
	return nil
}

func (m *MemStore) AttachToFacility(_ context.Context, ownerUserID, facilityID, purpose string, fileIDs []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.attachable(ownerUserID, facilityID, purpose, fileIDs); err != nil {
		return err
	}
	for _, id := range fileIDs {
		f := m.files[id]
		f.FacilityID = facilityID
		m.files[id] = f
	}
	return nil
}

func (m *MemStore) CheckAttachable(_ context.Context, ownerUserID, facilityID, purpose string, fileIDs []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.attachable(ownerUserID, facilityID, purpose, fileIDs)
}

func (m *MemStore) Stale(_ context.Context, pendingBefore, readyBefore time.Time, limit int) ([]domain.File, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []domain.File
	for _, f := range m.files {
		pending := f.Status == domain.StatusPending && f.CreatedAt.Before(pendingBefore)
		ready := f.Status == domain.StatusReady && f.CreatedAt.Before(readyBefore) && !f.Attached() && f.Purpose != domain.PurposeAvatar
		if pending || ready {
			out = append(out, f)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// Status returns a file's status (test helper).
func (m *MemStore) Status(id string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.files[id].Status
}
