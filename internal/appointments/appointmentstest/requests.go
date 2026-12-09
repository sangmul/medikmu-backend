package appointmentstest

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/sangmul/medikmu-backend/internal/appointments/domain"
)

func (m *MemStore) hydrateRequest(r domain.Request) domain.Request {
	if r.Doctor != nil {
		d := *r.Doctor
		d.FullName = m.doctors[key{r.FacilityID, d.ID}].FullName
		r.Doctor = &d
	}
	return r
}

func (m *MemStore) findRequest(facilityID, id string) (*domain.Request, bool) {
	r, ok := m.requests[id]
	if !ok || r.FacilityID != facilityID {
		return nil, false
	}
	return r, true
}

func (m *MemStore) CreateRequest(_ context.Context, r domain.Request) (domain.Request, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r.Doctor != nil {
		if _, ok := m.doctors[key{r.FacilityID, r.Doctor.ID}]; !ok {
			return domain.Request{}, domain.ErrDoctorNotFound
		}
	}
	m.seq++
	r.ID = fmt.Sprintf("00000000-0000-4000-9000-%012d", m.seq)
	r.Status = domain.RequestPending
	r.ResolvedAt, r.ResolvedBy, r.AppointmentID, r.DeclineReason = nil, "", "", ""
	m.requests[r.ID] = &r
	return m.hydrateRequest(r), nil
}

func (m *MemStore) GetRequest(_ context.Context, facilityID, id string) (domain.Request, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, ok := m.findRequest(facilityID, id); ok {
		return m.hydrateRequest(*r), nil
	}
	return domain.Request{}, domain.ErrNotFound
}

func (m *MemStore) ListRequests(_ context.Context, facilityID string, f domain.RequestFilter) ([]domain.Request, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []domain.Request
	for _, r := range m.requests {
		switch {
		case r.FacilityID != facilityID:
		case f.Status != "" && r.Status != f.Status:
		case f.DoctorID != "" && r.Doctor != nil && r.Doctor.ID != f.DoctorID:
		case f.Cursor != nil && !afterCursor(*r, *f.Cursor):
		default:
			out = append(out, m.hydrateRequest(*r))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	if len(out) > f.Limit+1 {
		out = out[:f.Limit+1]
	}
	return out, nil
}

func afterCursor(r domain.Request, c domain.RequestCursor) bool {
	return r.CreatedAt.After(c.CreatedAt) || r.CreatedAt.Equal(c.CreatedAt) && r.ID > c.ID
}

func (m *MemStore) PendingRequestTotal(_ context.Context, facilityID string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, r := range m.requests {
		if r.FacilityID == facilityID && r.Status == domain.RequestPending {
			n++
		}
	}
	return n, nil
}

// ApproveRequest holds the store lock across the status change and the appointment insert, so like Postgres it is
// atomic: a failed insert leaves the request pending.
func (m *MemStore) ApproveRequest(_ context.Context, facilityID, id string, ap domain.Approval) (domain.Request, domain.Appointment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.findRequest(facilityID, id)
	if !ok {
		return domain.Request{}, domain.Appointment{}, domain.ErrNotFound
	}
	if r.Status != domain.RequestPending {
		return domain.Request{}, domain.Appointment{}, domain.ErrRequestResolved
	}
	appt, err := m.createLocked(ap.Appointment, ap.ActorID)
	if err != nil {
		return domain.Request{}, domain.Appointment{}, err
	}
	at := ap.At
	r.Status, r.ResolvedBy, r.ResolvedAt, r.AppointmentID = domain.RequestApproved, ap.ActorID, &at, appt.ID
	return m.hydrateRequest(*r), appt, nil
}

func (m *MemStore) DeclineRequest(_ context.Context, facilityID, id, actorID, reason string, at time.Time) (domain.Request, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.findRequest(facilityID, id)
	if !ok {
		return domain.Request{}, domain.ErrNotFound
	}
	if r.Status != domain.RequestPending {
		return domain.Request{}, domain.ErrRequestResolved
	}
	r.Status, r.DeclineReason, r.ResolvedBy, r.ResolvedAt = domain.RequestDeclined, reason, actorID, &at
	return m.hydrateRequest(*r), nil
}

func (m *MemStore) ExpireRequests(_ context.Context, now, cutoff time.Time) ([]domain.Request, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []domain.Request
	for _, r := range m.requests {
		if r.Status == domain.RequestPending && (r.PreferredStartsAt.Before(now) || r.CreatedAt.Before(cutoff)) {
			at := now
			r.Status, r.ResolvedAt = domain.RequestExpired, &at
			out = append(out, m.hydrateRequest(*r))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}
