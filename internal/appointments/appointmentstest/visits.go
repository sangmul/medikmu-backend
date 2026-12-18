package appointmentstest

import (
	"context"
	"slices"

	"github.com/sangmul/medikmu-backend/internal/appointments/domain"
)

// Transition mirrors the Postgres store: guarded by the current status, atomic under the mutex, with the same column
// effects, event and per-facility call sequence.
func (m *MemStore) Transition(_ context.Context, facilityID, id string, t domain.Transition) (domain.Appointment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.find(facilityID, id)
	if !ok {
		return domain.Appointment{}, domain.ErrNotFound
	}
	if !slices.Contains(t.From, r.a.Status) {
		return domain.Appointment{}, &domain.InvalidTransitionError{From: r.a.Status, To: t.To}
	}
	if t.PatientID != "" && r.a.Patient == nil {
		if _, ok := m.patients[key{facilityID, t.PatientID}]; !ok {
			return domain.Appointment{}, domain.ErrPatientNotFound
		}
	}
	if t.To == domain.StatusWaiting && r.a.Status == domain.StatusBooked && r.a.Patient == nil && t.PatientID == "" && !t.Unlinked {
		return domain.Appointment{}, domain.ErrPatientRequired
	}
	a := &r.a
	if t.PatientID != "" && a.Patient == nil {
		a.Patient = &domain.PatientRef{ID: t.PatientID}
	}
	at := t.At
	switch {
	case t.To == domain.StatusWaiting && a.Status == domain.StatusBooked:
		a.CheckedInAt = &at
	case t.To == domain.StatusBooked:
		a.CheckedInAt = nil
	}
	if t.To == domain.StatusInRoom && a.InRoomAt == nil {
		a.InRoomAt = &at
	}
	if t.Call {
		a.CalledAt = &at
		a.CallCount++
		m.callSeq[facilityID]++
		a.CallSeq = m.callSeq[facilityID]
	}
	if t.To == domain.StatusDone {
		a.CompletedAt = &at
		r.completedAt = &at
	}
	a.Status = t.To
	r.events = append(r.events, m.event(t.To, t.At, t.ActorID))
	return m.hydrate(*a), nil
}

// CallSettings returns the saved settings or the defaults.
func (m *MemStore) CallSettings(_ context.Context, facilityID string) (domain.CallSettings, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c, ok := m.settings[facilityID]; ok {
		return c, nil
	}
	return domain.DefaultCallSettings(), nil
}

// SaveCallSettings stores the settings.
func (m *MemStore) SaveCallSettings(_ context.Context, facilityID, _ string, c domain.CallSettings) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.settings[facilityID] = c
	return nil
}

// Extras is a fake domain.VisitExtras.
type Extras struct{ ByID map[string]domain.VisitExtra }

var _ domain.VisitExtras = Extras{}

// VisitExtras returns the configured extras of the requested visits.
func (e Extras) VisitExtras(_ context.Context, _ string, ids []string) (map[string]domain.VisitExtra, error) {
	out := map[string]domain.VisitExtra{}
	for _, id := range ids {
		if x, ok := e.ByID[id]; ok {
			out[id] = x
		}
	}
	return out, nil
}
