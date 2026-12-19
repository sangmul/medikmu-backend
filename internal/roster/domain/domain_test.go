package domain_test

import (
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/roster/domain"
)

func TestShiftAtBoundaries(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Jakarta")
	tests := []struct {
		at         string
		date, want string
	}{
		{"2026-10-21 06:59", "2026-10-20", domain.Night}, // after midnight belongs to the previous day's night
		{"2026-10-21 00:00", "2026-10-20", domain.Night},
		{"2026-10-21 07:00", "2026-10-21", domain.Morning},
		{"2026-10-21 13:59", "2026-10-21", domain.Morning},
		{"2026-10-21 14:00", "2026-10-21", domain.Afternoon},
		{"2026-10-21 20:59", "2026-10-21", domain.Afternoon},
		{"2026-10-21 21:00", "2026-10-21", domain.Night},
		{"2026-10-21 23:59", "2026-10-21", domain.Night},
		{"2026-11-01 03:00", "2026-10-31", domain.Night}, // across a month end
		{"2027-01-01 00:30", "2026-12-31", domain.Night}, // across a year end
	}
	for _, tc := range tests {
		t.Run(tc.at, func(t *testing.T) {
			at, err := time.ParseInLocation("2006-01-02 15:04", tc.at, loc)
			if err != nil {
				t.Fatal(err)
			}
			d, s := domain.ShiftAt(at, loc)
			if d != tc.date || s != tc.want {
				t.Fatalf("ShiftAt = %s %s, want %s %s", d, s, tc.date, tc.want)
			}
			// The same moment given in UTC lands on the same roster slot: the zone is the facility's, not the caller's.
			if d2, s2 := domain.ShiftAt(at.UTC(), loc); d2 != d || s2 != s {
				t.Fatalf("UTC input differs: %s %s", d2, s2)
			}
		})
	}
}

func TestRestConflict(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Jakarta")
	keys := func(ks ...string) map[string]bool {
		m := map[string]bool{}
		for _, k := range ks {
			m[k] = true
		}
		return m
	}
	tests := []struct {
		name  string
		date  string
		shift string
		duty  map[string]bool
		want  bool
	}{
		{"morning after a night duty", "2026-10-22", domain.Morning, keys("2026-10-21|night"), true},
		{"afternoon after a night duty is fine", "2026-10-22", domain.Afternoon, keys("2026-10-21|night"), false},
		{"night before a morning duty", "2026-10-21", domain.Night, keys("2026-10-22|morning"), true},
		{"night before an afternoon duty is fine", "2026-10-21", domain.Night, keys("2026-10-22|afternoon"), false},
		{"morning after a morning is fine", "2026-10-22", domain.Morning, keys("2026-10-21|morning"), false},
		{"across a month end", "2026-11-01", domain.Morning, keys("2026-10-31|night"), true},
		{"no other duty", "2026-10-22", domain.Morning, keys(), false},
	}
	for _, tc := range tests {
		if got := domain.RestConflict(tc.date, tc.shift, tc.duty, loc); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}
