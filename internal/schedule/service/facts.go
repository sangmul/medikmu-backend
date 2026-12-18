package service

import (
	"context"
	"fmt"
	"time"

	"github.com/sangmul/medikmu-backend/internal/schedule/domain"
	"github.com/sangmul/medikmu-backend/internal/schedule/slots"
)

// These two methods answer the appointments module (through adapters in cmd/api/main.go). They take the facility
// explicitly and do no role check: the appointments service has authorized the caller.

// LeaveOn returns the leave of the doctor covering the civil date (YYYY-MM-DD, facility time zone), or nil.
func (s *Service) LeaveOn(ctx context.Context, facilityID, userID, date string) (*domain.Leave, error) {
	leaves, err := s.store.ListLeaves(ctx, facilityID, userID, date, date)
	if err != nil {
		return nil, err
	}
	for i := range leaves {
		if leaves[i].From <= date && date <= leaves[i].To {
			l := leaves[i]
			return &l, nil
		}
	}
	return nil, nil
}

// HoursAt reports whether the visit [start, start+minutes) lies completely inside one working range of the doctor on
// its local date, and the room of that range.
func (s *Service) HoursAt(ctx context.Context, facilityID, userID string, start time.Time, minutes int) (bool, string, error) {
	doc, err := s.store.Doctor(ctx, facilityID, userID)
	if err != nil {
		return false, "", err
	}
	loc, err := time.LoadLocation(doc.Timezone)
	if err != nil {
		return false, "", fmt.Errorf("load facility time zone: %w", err)
	}
	hours, err := s.store.Hours(ctx, facilityID, userID)
	if err != nil {
		return false, "", err
	}
	l := start.In(loc)
	from := l.Hour()*60 + l.Minute()
	for _, h := range hours {
		if h.Weekday == int(l.Weekday()) && from >= h.StartMin && from+minutes <= h.EndMin {
			return true, h.Room, nil
		}
	}
	return false, "", nil
}

// OpenSlot is one candidate start time of the public directory: the instant, its end, and whether it can still be booked.
// The reason a slot is not available (booked, leave) is never exposed.
type OpenSlot struct {
	StartsAt, EndsAt time.Time
	Available        bool
}

// OpenDay is one civil date of OpenRange.
type OpenDay struct {
	Date  string
	Slots []OpenSlot
}

// OpenRange is the slot grid of a doctor over [from, to] for the patient app. Like LeaveOn and HoursAt it is a fact for
// other modules: no role is checked here (the caller is the public directory, which only asks about doctors that opted in).
// Past slots are omitted; a day off or leave day has no slots; booked slots stay in the list as unavailable. Slots are
// as long as the doctor's profile visit length.
func (s *Service) OpenRange(ctx context.Context, facilityID, userID, from, to string) (timezone string, slotMinutes int, days []OpenDay, err error) {
	doc, err := s.store.Doctor(ctx, facilityID, userID)
	if err != nil {
		return "", 0, nil, err
	}
	f, ferr := slots.ParseDate(from)
	t, terr := slots.ParseDate(to)
	if ferr != nil || terr != nil || t.Before(f) || int(t.Sub(f).Hours()/24)+1 > domain.MaxAvailabilityDays {
		return "", 0, nil, &domain.ValidationError{Fields: map[string]string{"to": "rentang tanggal tidak valid"}}
	}
	loc, err := time.LoadLocation(doc.Timezone)
	if err != nil {
		return "", 0, nil, fmt.Errorf("load facility time zone: %w", err)
	}
	in, err := s.inputs(ctx, facilityID, userID, from, to, loc)
	if err != nil {
		return "", 0, nil, err
	}
	now := s.now()
	length := time.Duration(doc.SlotMinutes) * time.Minute
	for d := f; !d.After(t); d = d.AddDate(0, 0, 1) {
		day, err := slots.Compute(slots.Params{Hours: in.hours, Leaves: in.leaves, Busy: in.busy, Date: d.Format(slots.DateLayout),
			Minutes: doc.SlotMinutes, SlotMinutes: doc.SlotMinutes, Loc: loc, Now: now})
		if err != nil {
			return "", 0, nil, err
		}
		od := OpenDay{Date: day.Date, Slots: []OpenSlot{}}
		for _, sl := range day.Slots {
			if sl.Reason == slots.ReasonPast {
				continue
			}
			od.Slots = append(od.Slots, OpenSlot{StartsAt: sl.StartsAt.UTC(), EndsAt: sl.StartsAt.Add(length).UTC(), Available: sl.Available})
		}
		days = append(days, od)
	}
	return doc.Timezone, doc.SlotMinutes, days, nil
}
