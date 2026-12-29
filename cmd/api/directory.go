package main

import (
	"context"
	"errors"

	appointmentsdomain "github.com/sangmul/medikmu-backend/internal/appointments/domain"
	appointmentsservice "github.com/sangmul/medikmu-backend/internal/appointments/service"
	directorydomain "github.com/sangmul/medikmu-backend/internal/directory/domain"
	directoryservice "github.com/sangmul/medikmu-backend/internal/directory/service"
	familydomain "github.com/sangmul/medikmu-backend/internal/family/domain"
	familyservice "github.com/sangmul/medikmu-backend/internal/family/service"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	scheduleservice "github.com/sangmul/medikmu-backend/internal/schedule/service"
)

// directorySlots answers the directory's Slots port from the schedule module: the same computation the staff calendar uses,
// so next_slots and /slots cannot disagree with it.
type directorySlots struct{ schedule *scheduleservice.Service }

var _ directorydomain.Slots = directorySlots{}

func (d directorySlots) Range(ctx context.Context, facilityID, userID, from, to string) (string, []directorydomain.SlotDay, error) {
	tz, _, days, err := d.schedule.OpenRange(ctx, facilityID, userID, from, to)
	if err != nil {
		return "", nil, err
	}
	out := make([]directorydomain.SlotDay, len(days))
	for i, day := range days {
		out[i] = directorydomain.SlotDay{Date: day.Date, Slots: make([]directorydomain.Slot, len(day.Slots))}
		for j, s := range day.Slots {
			out[i].Slots[j] = directorydomain.Slot{StartsAt: s.StartsAt, EndsAt: s.EndsAt, Available: s.Available}
		}
	}
	return tz, out, nil
}

// bookingDirectory answers the appointments module's Directory port from the doctor directory: the public doctor id, the
// fee and reasons, and the same slot grid the directory shows.
type bookingDirectory struct{ dir *directoryservice.Service }

var _ appointmentsdomain.Directory = (*bookingDirectory)(nil)

func toBookable(d directorydomain.Doctor) appointmentsdomain.BookableDoctor {
	reasons := make([]appointmentsdomain.Reason, len(directorydomain.Reasons))
	for i, r := range directorydomain.Reasons {
		reasons[i] = appointmentsdomain.Reason{Code: r.Code, Label: r.Label}
	}
	return appointmentsdomain.BookableDoctor{ProfileID: d.ID, UserID: d.UserID, FacilityID: d.Facility.ID, Name: d.Name, Specialty: d.Specialty,
		SpecialtyLabel: directorydomain.SpecialtyLabels[d.Specialty], SlotMinutes: d.SlotMinutes, FeeInPerson: d.FeeInPerson, FeeVideo: d.FeeVideo,
		Facility: appointmentsdomain.FacilityInfo{ID: d.Facility.ID, Name: d.Facility.Name, Address: d.Facility.Address, Phone: d.Facility.Phone, Timezone: d.Facility.Timezone},
		Reasons:  reasons}
}

func (b *bookingDirectory) ByProfile(ctx context.Context, profileID string) (appointmentsdomain.BookableDoctor, error) {
	if b.dir == nil {
		return appointmentsdomain.BookableDoctor{}, appointmentsservice.ErrBookingsDown
	}
	d, err := b.dir.Bookable(ctx, profileID)
	if errors.Is(err, directorydomain.ErrNotFound) {
		return appointmentsdomain.BookableDoctor{}, appointmentsdomain.ErrDoctorNotFound
	}
	if err != nil {
		return appointmentsdomain.BookableDoctor{}, err
	}
	return toBookable(d), nil
}

func (b *bookingDirectory) ByUser(ctx context.Context, facilityID, userID string) (appointmentsdomain.BookableDoctor, error) {
	if b.dir == nil {
		return appointmentsdomain.BookableDoctor{}, appointmentsservice.ErrBookingsDown
	}
	d, err := b.dir.ByUser(ctx, facilityID, userID)
	if errors.Is(err, directorydomain.ErrNotFound) {
		return appointmentsdomain.BookableDoctor{}, appointmentsdomain.ErrDoctorNotFound
	}
	if err != nil {
		return appointmentsdomain.BookableDoctor{}, err
	}
	return toBookable(d), nil
}

func (b *bookingDirectory) Slots(ctx context.Context, facilityID, userID, from, to string) ([]appointmentsdomain.OpenSlot, error) {
	if b.dir == nil {
		return nil, appointmentsservice.ErrBookingsDown
	}
	days, err := b.dir.Grid(ctx, directorydomain.Doctor{UserID: userID, Facility: directorydomain.FacilityRef{ID: facilityID}}, from, to)
	if err != nil {
		return nil, err
	}
	var out []appointmentsdomain.OpenSlot
	for _, day := range days {
		for _, s := range day.Slots {
			out = append(out, appointmentsdomain.OpenSlot{StartsAt: s.StartsAt, Available: s.Available})
		}
	}
	return out, nil
}

// bookingFamily answers the appointments module's Family port from the family module: a member of another account is
// not found.
type bookingFamily struct{ svc *familyservice.Service }

var _ appointmentsdomain.Family = (*bookingFamily)(nil)

func (f *bookingFamily) Member(ctx context.Context, userID, memberID string) (appointmentsdomain.FamilyMember, error) {
	if f.svc == nil {
		return appointmentsdomain.FamilyMember{}, appointmentsservice.ErrBookingsDown
	}
	m, err := f.svc.Get(ctx, authctx.Principal{UserID: userID}, memberID)
	if errors.Is(err, familydomain.ErrNotFound) {
		return appointmentsdomain.FamilyMember{}, appointmentsdomain.ErrFamilyMemberNotFound
	}
	if err != nil {
		return appointmentsdomain.FamilyMember{}, err
	}
	return appointmentsdomain.FamilyMember{ID: m.ID, FullName: m.FullName, BirthDate: m.BirthDate.Format("2006-01-02"), Sex: m.Sex}, nil
}
