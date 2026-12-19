package domain_test

import (
	"errors"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/inpatient/domain"
)

func TestBedName(t *testing.T) {
	for i, want := range map[int]string{0: "A-01", 9: "A-10", 10: "B-01", 29: "C-10"} {
		if got := domain.BedName(i); got != want {
			t.Errorf("BedName(%d) = %s, want %s", i, got, want)
		}
	}
	if domain.BedWard(10) != "B" || domain.BedWard(29) != "C" {
		t.Error("BedWard wrong")
	}
}

func TestStayDayAroundMidnightJakarta(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Jakarta")
	tests := []struct {
		name     string
		admitted string
		now      string
		want     int
	}{
		{"same day", "2026-10-01T01:00:00+07:00", "2026-10-01T23:59:00+07:00", 1},
		{"after local midnight", "2026-10-01T23:59:00+07:00", "2026-10-02T00:01:00+07:00", 2},
		// 17:30 UTC is 00:30 WIB the next day: the UTC date is still the 1st but the local day has turned.
		{"utc date differs from local", "2026-10-01T10:00:00+07:00", "2026-10-01T17:30:00Z", 2},
		{"seventh day", "2026-10-01T08:00:00+07:00", "2026-10-07T20:00:00+07:00", 7},
		{"eighth day", "2026-10-01T08:00:00+07:00", "2026-10-08T00:00:00+07:00", 8},
		{"clock skew never goes below one", "2026-10-02T08:00:00+07:00", "2026-10-01T08:00:00+07:00", 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := time.Parse(time.RFC3339, tc.admitted)
			n, _ := time.Parse(time.RFC3339, tc.now)
			got := domain.StayDay(a, n, loc)
			if got != tc.want {
				t.Fatalf("StayDay = %d, want %d", got, tc.want)
			}
		})
	}
	if !domain.NearLimit(7) || domain.NearLimit(6) || domain.NearLimit(8) || !domain.OverStay(8) || domain.OverStay(7) {
		t.Error("limit rules wrong")
	}
}

func beds(n int, busy ...int) []domain.Bed {
	out := make([]domain.Bed, n)
	for i := range out {
		out[i] = domain.Bed{Ordinal: i, Status: domain.StatusAvailable}
	}
	for _, b := range busy {
		out[b].Status = domain.StatusOccupied
	}
	return out
}

func TestPlanResize(t *testing.T) {
	tests := []struct {
		name    string
		current []domain.Bed
		count   int
		add     int
		remove  int
		min     int // >0 means a BedsInUseError
	}{
		{"grow from none", nil, 12, 12, 0, 0},
		{"same", beds(5), 5, 0, 0, 0},
		{"shrink free beds", beds(10), 4, 0, 6, 0},
		{"shrink to zero", beds(3), 0, 0, 3, 0},
		{"occupied bed blocks", beds(10, 7), 5, 0, 0, 8},
		{"occupied below the cut is fine", beds(10, 2), 5, 0, 5, 0},
		{"cleaning bed blocks", append(beds(5)[:4], domain.Bed{Ordinal: 4, Status: domain.StatusCleaning}), 4, 0, 0, 5},
		{"out of service blocks", append(beds(5)[:4], domain.Bed{Ordinal: 4, Status: domain.StatusOutOfService}), 3, 0, 0, 5},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, err := domain.PlanResize(tc.current, tc.count)
			if tc.min > 0 {
				var biu *domain.BedsInUseError
				if !errors.As(err, &biu) || biu.Min != tc.min {
					t.Fatalf("err = %v, want BedsInUseError{Min:%d}", err, tc.min)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(p.Add) != tc.add || len(p.Remove) != tc.remove {
				t.Fatalf("plan add=%d remove=%d, want %d/%d", len(p.Add), len(p.Remove), tc.add, tc.remove)
			}
		})
	}
}
