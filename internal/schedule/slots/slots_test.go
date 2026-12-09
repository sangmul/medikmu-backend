package slots_test

import (
	"reflect"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/schedule/slots"
)

func zone(t *testing.T, name string) *time.Location {
	t.Helper()
	l, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func hr(wd, from, to int) slots.HourRange {
	return slots.HourRange{Weekday: wd, StartMin: from * 60, EndMin: to * 60}
}

// times lists "HH:MM" or "HH:MM!reason" for readable comparisons.
func times(ss []slots.Slot) []string {
	out := []string{}
	for _, s := range ss {
		if s.Available {
			out = append(out, s.Time)
		} else {
			out = append(out, s.Time+"!"+s.Reason)
		}
	}
	return out
}

// 2026-12-02 is a Wednesday (weekday 3); 2026-12-06 is a Sunday.
func TestCompute(t *testing.T) {
	wib := zone(t, "Asia/Jakarta")
	wita := zone(t, "Asia/Makassar")
	wit := zone(t, "Asia/Jayapura")
	utc := func(y, m, d, h, mi int) time.Time { return time.Date(y, time.Month(m), d, h, mi, 0, 0, time.UTC) }
	morning := now(2026, 12, 1, 3, 0) // 10:00 WIB on the 1st: every slot of the 2nd is in the future

	tests := []struct {
		name        string
		p           slots.Params
		wantWorking bool
		wantLeave   string
		want        []string
	}{
		{
			name:        "simple range, 30 minute step",
			p:           slots.Params{Hours: []slots.HourRange{hr(3, 8, 10)}, Date: "2026-12-02", Minutes: 30, SlotMinutes: 30, Loc: wib, Now: morning},
			wantWorking: true,
			want:        []string{"08:00", "08:30", "09:00", "09:30"},
		},
		{
			name:        "duration longer than step: visit must fit before the end",
			p:           slots.Params{Hours: []slots.HourRange{hr(3, 8, 10)}, Date: "2026-12-02", Minutes: 60, SlotMinutes: 30, Loc: wib, Now: morning},
			wantWorking: true,
			want:        []string{"08:00", "08:30", "09:00"},
		},
		{
			name:        "60 minute visit cannot start at 14:30 when hours end at 15:00",
			p:           slots.Params{Hours: []slots.HourRange{hr(3, 14, 15)}, Date: "2026-12-02", Minutes: 60, SlotMinutes: 30, Loc: wib, Now: morning},
			wantWorking: true,
			want:        []string{"14:00"},
		},
		{
			name:        "duration longer than the whole range gives no slots but still working",
			p:           slots.Params{Hours: []slots.HourRange{hr(3, 8, 9)}, Date: "2026-12-02", Minutes: 90, SlotMinutes: 30, Loc: wib, Now: morning},
			wantWorking: true,
			want:        []string{},
		},
		{
			name:        "lunch gap: two ranges, no slot inside the gap",
			p:           slots.Params{Hours: []slots.HourRange{hr(3, 13, 14), hr(3, 8, 10)}, Date: "2026-12-02", Minutes: 60, SlotMinutes: 60, Loc: wib, Now: morning},
			wantWorking: true,
			want:        []string{"08:00", "09:00", "13:00"},
		},
		{
			name:        "step is the profile slot length (45 minutes)",
			p:           slots.Params{Hours: []slots.HourRange{hr(3, 8, 10)}, Date: "2026-12-02", Minutes: 45, SlotMinutes: 45, Loc: wib, Now: morning},
			wantWorking: true,
			want:        []string{"08:00", "08:45"},
		},
		{
			name:        "day off (Sunday has no hours)",
			p:           slots.Params{Hours: []slots.HourRange{hr(3, 8, 10)}, Date: "2026-12-06", Minutes: 30, SlotMinutes: 30, Loc: wib, Now: morning},
			wantWorking: false,
			want:        []string{},
		},
		{
			name: "booked slot overlapping the visit (60 minutes blocks 08:30 start too)",
			p: slots.Params{
				Hours: []slots.HourRange{hr(3, 8, 11)}, Date: "2026-12-02", Minutes: 60, SlotMinutes: 30, Loc: wib, Now: morning,
				// 09:00-09:30 WIB booked (02:00 UTC).
				Busy: []slots.Interval{{Start: utc(2026, 12, 2, 2, 0), End: utc(2026, 12, 2, 2, 30)}},
			},
			wantWorking: true,
			want:        []string{"08:00", "08:30!booked", "09:00!booked", "09:30", "10:00"},
		},
		{
			name: "busy interval ending exactly at slot start does not block it (half-open)",
			p: slots.Params{
				Hours: []slots.HourRange{hr(3, 8, 10)}, Date: "2026-12-02", Minutes: 30, SlotMinutes: 30, Loc: wib, Now: morning,
				Busy: []slots.Interval{{Start: utc(2026, 12, 2, 1, 0), End: utc(2026, 12, 2, 1, 30)}}, // 08:00-08:30 WIB
			},
			wantWorking: true,
			want:        []string{"08:00!booked", "08:30", "09:00", "09:30"},
		},
		{
			name: "past slots today (now 09:10 WIB): started slots are past, later ones free",
			p: slots.Params{
				Hours: []slots.HourRange{hr(3, 8, 10)}, Date: "2026-12-02", Minutes: 30, SlotMinutes: 30, Loc: wib,
				Now: utc(2026, 12, 2, 2, 10),
			},
			wantWorking: true,
			want:        []string{"08:00!past", "08:30!past", "09:00!past", "09:30"},
		},
		{
			name: "slot starting exactly now is past",
			p: slots.Params{
				Hours: []slots.HourRange{hr(3, 8, 9)}, Date: "2026-12-02", Minutes: 30, SlotMinutes: 30, Loc: wib,
				Now: utc(2026, 12, 2, 1, 30),
			},
			wantWorking: true,
			want:        []string{"08:00!past", "08:30!past"},
		},
		{
			name: "a past date is not working",
			p: slots.Params{
				Hours: []slots.HourRange{hr(3, 8, 10)}, Date: "2026-12-02", Minutes: 30, SlotMinutes: 30, Loc: wib,
				Now: utc(2026, 12, 3, 1, 0),
			},
			wantWorking: false,
			want:        []string{},
		},
		{
			name: "leave covers the date: not working, leave returned, no slots",
			p: slots.Params{
				Hours: []slots.HourRange{hr(3, 8, 10)}, Date: "2026-12-02", Minutes: 30, SlotMinutes: 30, Loc: wib, Now: morning,
				Leaves: []slots.Leave{{ID: "l1", From: "2026-12-02", To: "2026-12-02", Type: "sick"}},
			},
			wantWorking: false,
			wantLeave:   "l1",
			want:        []string{},
		},
		{
			name: "leave first day inclusive",
			p: slots.Params{
				Hours: []slots.HourRange{hr(3, 8, 9)}, Date: "2026-12-02", Minutes: 30, SlotMinutes: 30, Loc: wib, Now: morning,
				Leaves: []slots.Leave{{ID: "l1", From: "2026-12-02", To: "2026-12-05"}},
			},
			wantLeave: "l1", want: []string{},
		},
		{
			name: "leave last day inclusive",
			p: slots.Params{
				Hours: []slots.HourRange{hr(3, 8, 9)}, Date: "2026-12-02", Minutes: 30, SlotMinutes: 30, Loc: wib, Now: morning,
				Leaves: []slots.Leave{{ID: "l1", From: "2026-11-28", To: "2026-12-02"}},
			},
			wantLeave: "l1", want: []string{},
		},
		{
			name: "day after leave ends is working",
			p: slots.Params{
				Hours: []slots.HourRange{hr(3, 8, 9)}, Date: "2026-12-02", Minutes: 30, SlotMinutes: 30, Loc: wib, Now: morning,
				Leaves: []slots.Leave{{ID: "l1", From: "2026-11-28", To: "2026-12-01"}},
			},
			wantWorking: true, want: []string{"08:00", "08:30"},
		},
		{
			name: "day before leave starts is working",
			p: slots.Params{
				Hours: []slots.HourRange{hr(3, 8, 9)}, Date: "2026-12-02", Minutes: 30, SlotMinutes: 30, Loc: wib, Now: morning,
				Leaves: []slots.Leave{{ID: "l1", From: "2026-12-03", To: "2026-12-04"}},
			},
			wantWorking: true, want: []string{"08:00", "08:30"},
		},
		{
			name: "WITA is UTC+8: 08:00 local is 00:00 UTC, so a slot at 00:00 UTC is booked at 08:00",
			p: slots.Params{
				Hours: []slots.HourRange{hr(3, 8, 9)}, Date: "2026-12-02", Minutes: 30, SlotMinutes: 30, Loc: wita, Now: morning,
				Busy: []slots.Interval{{Start: utc(2026, 12, 2, 0, 0), End: utc(2026, 12, 2, 0, 30)}},
			},
			wantWorking: true, want: []string{"08:00!booked", "08:30"},
		},
		{
			name: "WIT is UTC+9: 08:00 local is 23:00 UTC of the previous day",
			p: slots.Params{
				Hours: []slots.HourRange{hr(3, 8, 9)}, Date: "2026-12-02", Minutes: 30, SlotMinutes: 30, Loc: wit, Now: morning,
				Busy: []slots.Interval{{Start: utc(2026, 12, 1, 23, 0), End: utc(2026, 12, 1, 23, 30)}},
			},
			wantWorking: true, want: []string{"08:00!booked", "08:30"},
		},
		{
			name: "day boundary: 00:00 UTC is 07:00 WIB, so it blocks the 07:00 slot of that WIB date",
			p: slots.Params{
				Hours: []slots.HourRange{hr(3, 7, 8)}, Date: "2026-12-02", Minutes: 30, SlotMinutes: 30, Loc: wib, Now: morning,
				Busy: []slots.Interval{{Start: utc(2026, 12, 2, 0, 0), End: utc(2026, 12, 2, 0, 30)}},
			},
			wantWorking: true, want: []string{"07:00!booked", "07:30"},
		},
		{
			name: "weekday follows the facility zone, not UTC (Sunday 06:00 WIB is still Saturday in UTC)",
			p: slots.Params{
				Hours: []slots.HourRange{hr(0, 6, 7)}, Date: "2026-12-06", Minutes: 30, SlotMinutes: 30, Loc: wib, Now: morning,
			},
			wantWorking: true, want: []string{"06:00", "06:30"},
		},
		{
			name: "today is decided in the facility zone: 23:30 UTC on the 1st is already the 2nd in WIB",
			p: slots.Params{
				Hours: []slots.HourRange{hr(3, 8, 9)}, Date: "2026-12-01", Minutes: 30, SlotMinutes: 30, Loc: wib,
				Now: utc(2026, 12, 1, 23, 30),
			},
			wantWorking: false, want: []string{},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := slots.Compute(tc.p)
			if err != nil {
				t.Fatal(err)
			}
			if got.Working != tc.wantWorking {
				t.Errorf("working = %v, want %v", got.Working, tc.wantWorking)
			}
			gotLeave := ""
			if got.Leave != nil {
				gotLeave = got.Leave.ID
			}
			if gotLeave != tc.wantLeave {
				t.Errorf("leave = %q, want %q", gotLeave, tc.wantLeave)
			}
			if g := times(got.Slots); !reflect.DeepEqual(g, tc.want) {
				t.Errorf("slots = %v, want %v", g, tc.want)
			}
		})
	}
}

func now(y, m, d, h, mi int) time.Time {
	return time.Date(y, time.Month(m), d, h, mi, 0, 0, time.UTC)
}

func TestStartsAtIsTheLocalInstant(t *testing.T) {
	for _, tc := range []struct {
		zone string
		want string
	}{
		{"Asia/Jakarta", "2026-12-02T01:00:00Z"},
		{"Asia/Makassar", "2026-12-02T00:00:00Z"},
		{"Asia/Jayapura", "2026-12-01T23:00:00Z"},
	} {
		got, err := slots.Slots(slots.Params{
			Hours: []slots.HourRange{hr(3, 8, 9)}, Date: "2026-12-02", Minutes: 30, SlotMinutes: 30,
			Loc: zone(t, tc.zone), Now: now(2026, 12, 1, 0, 0),
		})
		if err != nil {
			t.Fatal(err)
		}
		if g := got[0].StartsAt.UTC().Format(time.RFC3339); g != tc.want {
			t.Errorf("%s: starts_at = %s, want %s", tc.zone, g, tc.want)
		}
	}
}

func TestComputeErrors(t *testing.T) {
	wib := zone(t, "Asia/Jakarta")
	for name, p := range map[string]slots.Params{
		"nil location": {Date: "2026-12-02", Minutes: 30, SlotMinutes: 30},
		"bad date":     {Date: "02-12-2026", Minutes: 30, SlotMinutes: 30, Loc: wib},
		"zero minutes": {Date: "2026-12-02", SlotMinutes: 30, Loc: wib},
		"zero step":    {Date: "2026-12-02", Minutes: 30, Loc: wib},
	} {
		if _, err := slots.Compute(p); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

func TestParseClock(t *testing.T) {
	for in, want := range map[string]int{"00:00": 0, "08:30": 510, "23:59": 1439} {
		if got, ok := slots.ParseClock(in); !ok || got != want {
			t.Errorf("ParseClock(%q) = %d,%v", in, got, ok)
		}
	}
	for _, in := range []string{"", "8:00", "24:00", "12:60", "12-00", "ab:cd", "08:300", "08:0x"} {
		if _, ok := slots.ParseClock(in); ok {
			t.Errorf("ParseClock(%q) should fail", in)
		}
	}
	if slots.Clock(510) != "08:30" {
		t.Error("Clock")
	}
}

func TestWithin(t *testing.T) {
	wib := zone(t, "Asia/Jakarta")
	hours := []slots.HourRange{hr(3, 8, 12), hr(3, 13, 15)}
	at := func(h, m int) time.Time { return time.Date(2026, 12, 2, h, m, 0, 0, wib) }
	for _, tc := range []struct {
		start   time.Time
		minutes int
		want    bool
	}{
		{at(8, 0), 30, true},
		{at(11, 30), 30, true},
		{at(11, 30), 60, false}, // runs into the lunch gap
		{at(12, 30), 30, false},
		{at(14, 30), 30, true},
		{at(14, 45), 30, false},
		{time.Date(2026, 12, 3, 9, 0, 0, 0, wib), 30, false}, // Thursday: no hours
	} {
		if got := slots.Within(hours, tc.start, tc.minutes, wib); got != tc.want {
			t.Errorf("Within(%v,%d) = %v, want %v", tc.start, tc.minutes, got, tc.want)
		}
	}
}
