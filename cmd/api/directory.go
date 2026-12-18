package main

import (
	"context"

	directorydomain "github.com/sangmul/medikmu-backend/internal/directory/domain"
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
