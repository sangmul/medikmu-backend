package domain_test

import (
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/prescriptions/domain"
)

func TestDurationDays(t *testing.T) {
	for _, c := range []struct {
		in   string
		days int
		ok   bool
	}{
		{"3 days", 3, true}, {"1 day", 1, true}, {"2 weeks", 14, true}, {"1 month", 30, true}, {"5 hari", 5, true}, {" 10 Days (finish)", 10, true},
		{"As needed", 0, false}, {"until finished", 0, false}, {"", 0, false}, {"0 days", 0, false}, {"days", 0, false},
	} {
		if days, ok := domain.DurationDays(c.in); days != c.days || ok != c.ok {
			t.Errorf("%q: got %d %v, want %d %v", c.in, days, ok, c.days, c.ok)
		}
	}
}

func TestAsNeeded(t *testing.T) {
	for _, c := range []struct {
		freq, dur string
		want      bool
	}{
		{"When wheezing", "3 days", true}, {"3 times a day", "As needed", true}, {"if fever above 38 C", "", true}, {"as needed", "", true},
		{"3 times a day, after meals", "3 days", false}, {"Once a day", "5 days", false}, {"Bila perlu", "", true},
	} {
		if got := domain.AsNeeded(c.freq, c.dur); got != c.want {
			t.Errorf("%q / %q: got %v", c.freq, c.dur, got)
		}
	}
}

func TestBuildMedicines(t *testing.T) {
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	row := func(signed time.Time, since string, it domain.Item) domain.MedicineRow {
		return domain.MedicineRow{PrescriptionID: "rx", SignedAt: signed, SinceDate: since, Item: it}
	}
	got := domain.BuildMedicines([]domain.MedicineRow{
		row(now.Add(-6*24*time.Hour), "2026-12-04", domain.Item{Name: "A", Dose: "1 tablet", Frequency: "Once a day", Duration: "5 days"}),
		row(now.Add(-8*24*time.Hour), "2026-12-02", domain.Item{Name: "B", Dose: "5 mL", Frequency: "", Duration: "1 week"}),
		row(now.Add(-8*24*time.Hour), "2026-12-02", domain.Item{Name: "C", Dose: "2 puffs", Frequency: "When wheezing", Duration: "As needed"}),
		row(now.Add(-30*24*time.Hour), "2026-11-10", domain.Item{Name: "D", Dose: "1", Frequency: "Once", Duration: "until finished"}),
	}, now)
	want := []domain.Medicine{
		{Name: "A", Detail: "1 tablet, Once a day", Since: "2026-12-04", EndsOn: "2026-12-09", Badge: "new", PrescriptionID: "rx"},
		{Name: "B", Detail: "5 mL", Since: "2026-12-02", EndsOn: "2026-12-09", Badge: "active", PrescriptionID: "rx"},
		{Name: "C", Detail: "2 puffs, When wheezing", Since: "2026-12-02", Badge: "as_needed", PrescriptionID: "rx"},
		{Name: "D", Detail: "1, Once", Since: "2026-11-10", Badge: "active", PrescriptionID: "rx"},
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%d: got %+v\nwant %+v", i, got[i], want[i])
		}
	}
}
