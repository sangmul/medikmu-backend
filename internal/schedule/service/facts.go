package service

import (
	"context"
	"fmt"
	"time"

	"github.com/sangmul/medikmu-backend/internal/schedule/domain"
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
