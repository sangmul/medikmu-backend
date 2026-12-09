// Package slots computes a doctor's bookable slots. It is a pure function of its inputs (weekly hours, leave,
// busy intervals, the date, the facility time zone and "now"): nothing here touches a database or the clock, so the
// appointments module (#13) and the mobile booking endpoints (#26) can reuse it as is.
//
// Slots are computed, not stored. Dates are civil dates ("YYYY-MM-DD") in the facility's time zone; instants
// are time.Time. Weekdays follow time.Weekday (0 = Sunday ... 6 = Saturday, same as Postgres EXTRACT(DOW)).
package slots

import (
	"fmt"
	"sort"
	"time"
)

// DateLayout is the civil date format.
const DateLayout = "2006-01-02"

// HourRange is one working range on a weekday, in minutes since local midnight (end exclusive).
type HourRange struct {
	Weekday  int // 0 = Sunday ... 6 = Saturday
	StartMin int
	EndMin   int
	Room     string // optional free-text room label
}

// Leave is a time-off period; both ends are inclusive civil dates.
type Leave struct {
	ID   string
	From string
	To   string
	Type string
}

// Interval is a half-open instant range [Start, End) during which the doctor is busy (an appointment).
type Interval struct {
	Start time.Time
	End   time.Time
}

// Slot is one candidate start time.
type Slot struct {
	Time      string    // local "HH:MM"
	StartsAt  time.Time // the instant
	Available bool
	Reason    string // "booked" or "past" when not available
}

// Unavailable reasons.
const (
	ReasonBooked = "booked"
	ReasonPast   = "past"
)

// Params is the input of Compute.
type Params struct {
	Hours       []HourRange
	Leaves      []Leave
	Busy        []Interval
	Date        string // civil date in Loc
	Minutes     int    // visit length that must fit completely inside one hours range
	SlotMinutes int    // step between consecutive candidate start times
	Loc         *time.Location
	Now         time.Time
}

// Day is the availability of one date.
type Day struct {
	Date    string
	Working bool        // false on a day off, on leave, and on a past day
	Leave   *Leave      // the leave covering the date, if any
	Hours   []HourRange // the ranges that apply (empty when not working)
	Slots   []Slot
}

// ParseDate parses a civil date.
func ParseDate(s string) (time.Time, error) {
	t, err := time.Parse(DateLayout, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse date %q: %w", s, err)
	}
	return t, nil
}

// Today returns the civil date of now in loc.
func Today(now time.Time, loc *time.Location) string { return now.In(loc).Format(DateLayout) }

// Clock formats minutes since midnight as "HH:MM".
func Clock(min int) string { return fmt.Sprintf("%02d:%02d", min/60, min%60) }

// ParseClock parses a strict "HH:MM" (00:00-23:59) into minutes since midnight.
func ParseClock(s string) (int, bool) {
	if len(s) != 5 || s[2] != ':' {
		return 0, false
	}
	for _, i := range []int{0, 1, 3, 4} {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	h, m := int(s[0]-'0')*10+int(s[1]-'0'), int(s[3]-'0')*10+int(s[4]-'0')
	if h > 23 || m > 59 {
		return 0, false
	}
	return h*60 + m, true
}

// LeaveOn returns the leave covering date (both ends inclusive), if any.
func LeaveOn(leaves []Leave, date string) *Leave {
	for i := range leaves {
		if leaves[i].From <= date && date <= leaves[i].To {
			l := leaves[i]
			return &l
		}
	}
	return nil
}

// Instant returns the instant of minute-of-day min on the civil date in loc.
func Instant(date string, min int, loc *time.Location) (time.Time, error) {
	d, err := ParseDate(date)
	if err != nil {
		return time.Time{}, err
	}
	return time.Date(d.Year(), d.Month(), d.Day(), min/60, min%60, 0, 0, loc), nil
}

// Slots returns the candidate slots of the date (see Compute).
func Slots(p Params) ([]Slot, error) {
	d, err := Compute(p)
	return d.Slots, err
}

// Compute works out one date. Rules:
//   - a date before today (in Loc) is not working;
//   - a date covered by leave is not working and carries the leave;
//   - otherwise the weekday's ranges apply; candidates start at each range start and step by SlotMinutes, and a
//     candidate is generated only if [start, start+Minutes) fits completely inside its range;
//   - a candidate that starts at or before Now is "past"; one overlapping a busy interval is "booked".
func Compute(p Params) (Day, error) {
	if p.Loc == nil {
		return Day{}, fmt.Errorf("slots: nil location")
	}
	if p.Minutes <= 0 || p.SlotMinutes <= 0 {
		return Day{}, fmt.Errorf("slots: minutes and slot minutes must be positive")
	}
	date, err := ParseDate(p.Date)
	if err != nil {
		return Day{}, err
	}
	out := Day{Date: p.Date, Hours: []HourRange{}, Slots: []Slot{}}
	if p.Date < Today(p.Now, p.Loc) {
		return out, nil
	}
	if l := LeaveOn(p.Leaves, p.Date); l != nil {
		out.Leave = l
		return out, nil
	}
	weekday := int(date.Weekday())
	for _, h := range p.Hours {
		if h.Weekday == weekday && h.EndMin > h.StartMin {
			out.Hours = append(out.Hours, h)
		}
	}
	if len(out.Hours) == 0 {
		return out, nil
	}
	sort.Slice(out.Hours, func(i, j int) bool { return out.Hours[i].StartMin < out.Hours[j].StartMin })
	out.Working = true

	length := time.Duration(p.Minutes) * time.Minute
	for _, h := range out.Hours {
		for m := h.StartMin; m+p.Minutes <= h.EndMin; m += p.SlotMinutes {
			start, _ := Instant(p.Date, m, p.Loc)
			s := Slot{Time: Clock(m), StartsAt: start, Available: true}
			switch {
			case !start.After(p.Now):
				s.Available, s.Reason = false, ReasonPast
			case overlaps(p.Busy, start, start.Add(length)):
				s.Available, s.Reason = false, ReasonBooked
			}
			out.Slots = append(out.Slots, s)
		}
	}
	return out, nil
}

func overlaps(busy []Interval, start, end time.Time) bool {
	for _, b := range busy {
		if b.Start.Before(end) && start.Before(b.End) {
			return true
		}
	}
	return false
}

// Within reports whether a visit [start, start+minutes) lies completely inside one of the weekday ranges on its
// local date. It is used to count visits that fall outside new hours.
func Within(hours []HourRange, start time.Time, minutes int, loc *time.Location) bool {
	l := start.In(loc)
	from := l.Hour()*60 + l.Minute()
	for _, h := range hours {
		if h.Weekday == int(l.Weekday()) && from >= h.StartMin && from+minutes <= h.EndMin {
			return true
		}
	}
	return false
}
