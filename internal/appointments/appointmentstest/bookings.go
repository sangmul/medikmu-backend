package appointmentstest

import (
	"context"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/appointments/domain"
)

var _ domain.BookingStore = (*MemStore)(nil)

var activeStatuses = []string{domain.StatusBooked, domain.StatusWaiting, domain.StatusInRoom, domain.StatusAtLab, domain.StatusBackFromLab}

func (m *MemStore) BookerGet(_ context.Context, userID, id string) (domain.Appointment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.rows {
		if r.a.ID == id && r.a.BookedByUserID == userID && r.a.Kind != domain.KindOpen {
			return m.hydrate(r.a), nil
		}
	}
	return domain.Appointment{}, domain.ErrNotFound
}

func (m *MemStore) BookerList(_ context.Context, userID string, f domain.BookerFilter) ([]domain.Appointment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	upcoming := func(a domain.Appointment) bool {
		return slices.Contains(activeStatuses, a.Status) && !a.EndsAt.Before(f.Now)
	}
	var up, past []domain.Appointment
	for _, r := range m.rows {
		a := r.a
		if a.BookedByUserID != userID || a.Kind == domain.KindOpen || (f.FamilyMemberID != "" && a.FamilyMemberID != f.FamilyMemberID) {
			continue
		}
		switch {
		case upcoming(a) && f.Scope != "past":
			up = append(up, m.hydrate(a))
		case !upcoming(a) && f.Scope != "upcoming":
			past = append(past, m.hydrate(a))
		}
	}
	sort.Slice(up, func(i, j int) bool { return up[i].StartsAt.Before(up[j].StartsAt) })
	sort.Slice(past, func(i, j int) bool { return past[i].StartsAt.After(past[j].StartsAt) })
	all := append(up, past...)
	if f.Offset >= len(all) {
		return nil, nil
	}
	all = all[f.Offset:]
	if len(all) > f.Limit+1 {
		all = all[:f.Limit+1]
	}
	return all, nil
}

func (m *MemStore) CountBookedSince(_ context.Context, userID string, since time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, r := range m.rows {
		if r.a.BookedByUserID == userID && !r.a.CreatedAt.Before(since) {
			n++
		}
	}
	return n, nil
}

func (m *MemStore) DuplicateBooking(_ context.Context, userID, familyMemberID, facilityID, doctorID string, from, to time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.rows {
		a := r.a
		if a.BookedByUserID == userID && strings.EqualFold(a.FamilyMemberID, familyMemberID) && a.FacilityID == facilityID && a.Doctor.ID == doctorID &&
			slices.Contains(activeStatuses, a.Status) && !a.StartsAt.Before(from) && a.StartsAt.Before(to) {
			return true, nil
		}
	}
	return false, nil
}

func (m *MemStore) QueueAhead(_ context.Context, facilityID, doctorID string, dayStart, dayEnd, before time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, r := range m.rows {
		a := r.a
		if a.FacilityID == facilityID && a.Doctor.ID == doctorID && a.Kind != domain.KindOpen && !a.StartsAt.Before(dayStart) && a.StartsAt.Before(dayEnd) &&
			a.StartsAt.Before(before) && slices.Contains([]string{domain.StatusWaiting, domain.StatusInRoom, domain.StatusAtLab, domain.StatusBackFromLab}, a.Status) {
			n++
		}
	}
	return n, nil
}

// LinkPatient mirrors the Postgres store.
func (m *MemStore) LinkPatient(_ context.Context, facilityID, id, patientID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.find(facilityID, id)
	if !ok {
		return domain.ErrNotFound
	}
	if r.a.Patient != nil {
		if strings.EqualFold(r.a.Patient.ID, patientID) {
			return nil
		}
		return domain.ErrPatientConflict
	}
	p, ok := m.patients[key{facilityID, patientID}]
	if !ok {
		return domain.ErrPatientNotFound
	}
	pp := p
	r.a.Patient = &pp
	return nil
}

// DoneVisits mirrors the Postgres store.
func (m *MemStore) DoneVisits(_ context.Context, facilityID, patientID string, from, to time.Time, limit, offset int) ([]domain.Appointment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var all []domain.Appointment
	for _, r := range m.rows {
		a := r.a
		if a.FacilityID != facilityID || a.Patient == nil || !strings.EqualFold(a.Patient.ID, patientID) || a.Status != domain.StatusDone {
			continue
		}
		if (!from.IsZero() && a.StartsAt.Before(from)) || (!to.IsZero() && !a.StartsAt.Before(to)) {
			continue
		}
		all = append(all, a)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].StartsAt.After(all[j].StartsAt) })
	if offset >= len(all) {
		return []domain.Appointment{}, nil
	}
	all = all[offset:]
	if limit < len(all) {
		all = all[:limit]
	}
	return all, nil
}

func (m *MemStore) HasBookingWith(_ context.Context, userID, familyMemberID, facilityID, doctorUserID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.rows {
		a := r.a
		if a.BookedByUserID == userID && a.FamilyMemberID == familyMemberID && a.FacilityID == facilityID && a.Doctor.ID == doctorUserID &&
			a.Status != domain.StatusCancelled && a.Kind != domain.KindOpen {
			return true, nil
		}
	}
	return false, nil
}

func (m *MemStore) HasVisitSince(_ context.Context, facilityID, patientID, familyMemberID string, since time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.rows {
		a := r.a
		byRecord := a.Patient != nil && a.Patient.ID == patientID
		byMember := familyMemberID != "" && a.FamilyMemberID == familyMemberID
		if a.FacilityID == facilityID && (byRecord || byMember) && a.Status != domain.StatusCancelled && a.Kind != domain.KindOpen && !a.StartsAt.Before(since) {
			return true, nil
		}
	}
	return false, nil
}
