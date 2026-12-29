package domain_test

import (
	"errors"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/inpatient/domain"
)

func wib() *time.Location { return time.FixedZone("WIB", 7*3600) }

func at(s string) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04", s, wib())
	if err != nil {
		panic(err)
	}
	return t.UTC()
}

func TestPlannedSlotsPerFrequency(t *testing.T) {
	cases := []struct {
		freq string
		want []string
	}{
		{"qd", []string{"2026-10-22 08:00"}},
		{"bid", []string{"2026-10-22 08:00", "2026-10-22 20:00"}},
		{"tid", []string{"2026-10-22 06:00", "2026-10-22 14:00", "2026-10-22 22:00"}},
		{"qid", []string{"2026-10-22 00:00", "2026-10-22 06:00", "2026-10-22 12:00", "2026-10-22 18:00"}},
		{"night", []string{"2026-10-22 21:00"}},
		{"prn", nil},
	}
	for _, c := range cases {
		o := domain.MedOrder{Freq: c.freq, StartDate: "2026-10-21"}
		got := o.PlannedSlots("2026-10-22", wib())
		if len(got) != len(c.want) {
			t.Fatalf("%s: %d slots, want %d", c.freq, len(got), len(c.want))
		}
		for i, w := range c.want {
			if !got[i].Equal(at(w)) {
				t.Errorf("%s slot %d = %s, want %s", c.freq, i, got[i].In(wib()), w)
			}
		}
	}
	// 06:00 WIB is 23:00 UTC of the day before: the slot belongs to the local day.
	o := domain.MedOrder{Freq: "tid", StartDate: "2026-10-22"}
	if first := o.PlannedSlots("2026-10-22", wib())[0]; first.Format(time.RFC3339) != "2026-10-21T23:00:00Z" {
		t.Fatalf("first tid slot = %s", first.Format(time.RFC3339))
	}
}

func TestCourseBoundsAndRunning(t *testing.T) {
	o := domain.MedOrder{Freq: "qd", StartDate: "2026-10-20", Days: ip(3)}
	for _, c := range []struct {
		date  string
		slots int
	}{{"2026-10-19", 0}, {"2026-10-20", 1}, {"2026-10-22", 1}, {"2026-10-23", 0}} {
		if n := len(o.PlannedSlots(c.date, wib())); n != c.slots {
			t.Errorf("%s: %d slots, want %d", c.date, n, c.slots)
		}
	}
	for _, c := range []struct {
		now      string
		day      int
		finished bool
	}{{"2026-10-20 07:00", 1, false}, {"2026-10-22 23:59", 3, false}, {"2026-10-23 00:00", 4, true}} {
		now := at(c.now)
		if d := o.DayOfCourse(now, wib()); d != c.day {
			t.Errorf("%s day = %d, want %d", c.now, d, c.day)
		}
		if f := o.Finished(now, wib()); f != c.finished || o.Running(now, wib()) == c.finished {
			t.Errorf("%s finished = %v", c.now, f)
		}
	}
	ongoing := domain.MedOrder{Freq: "qd", StartDate: "2026-10-01"}
	if !ongoing.Running(at("2026-12-01 10:00"), wib()) {
		t.Fatal("an ongoing order never finishes")
	}
	stopped := domain.MedOrder{Freq: "qd", StartDate: "2026-10-20", Stopped: &domain.Mark{}}
	if stopped.Running(at("2026-10-20 10:00"), wib()) {
		t.Fatal("a stopped order is not running")
	}
	held := domain.MedOrder{Freq: "qd", StartDate: "2026-10-20", Held: &domain.Mark{Reason: "BP low"}}
	if !held.Running(at("2026-10-20 10:00"), wib()) {
		t.Fatal("a held order is still running (the hold is its own state)")
	}
	// The order day is counted in local calendar days: an order written at 23:30 WIB is on day 2 half an hour later.
	late := domain.MedOrder{StartDate: "2026-10-20"}
	if d := late.DayOfCourse(at("2026-10-20 23:30"), wib()); d != 1 {
		t.Fatalf("day = %d", d)
	}
	if d := late.DayOfCourse(at("2026-10-21 00:00"), wib()); d != 2 {
		t.Fatalf("day = %d", d)
	}
}

func TestSlotState(t *testing.T) {
	slot := at("2026-10-22 14:00")
	given := &domain.Dose{Status: domain.StatusGiven}
	notGiven := &domain.Dose{Status: domain.StatusHeld}
	cases := []struct {
		name string
		now  string
		dose *domain.Dose
		held bool
		want string
	}{
		{"given wins", "2026-10-22 16:00", given, false, "given"},
		{"not given wins", "2026-10-22 16:00", notGiven, true, "held"},
		{"held order", "2026-10-22 13:30", nil, true, "order_held"},
		{"far ahead", "2026-10-22 12:00", nil, false, "later"},
		{"61 minutes ahead", "2026-10-22 12:59", nil, false, "later"},
		{"exactly 60 minutes ahead", "2026-10-22 13:00", nil, false, "soon"},
		{"on time", "2026-10-22 14:00", nil, false, "soon"},
		{"30 minutes past is not late yet", "2026-10-22 14:30", nil, false, "soon"},
		{"31 minutes past is late", "2026-10-22 14:31", nil, false, "late"},
	}
	for _, c := range cases {
		if got := domain.SlotState(slot, at(c.now), c.dose, c.held); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

func TestIsPlannedAndBlocked(t *testing.T) {
	o := domain.MedOrder{Freq: "bid", StartDate: "2026-10-22", Days: ip(1)}
	if !o.IsPlanned(at("2026-10-22 20:00"), wib()) || o.IsPlanned(at("2026-10-22 20:30"), wib()) || o.IsPlanned(at("2026-10-23 08:00"), wib()) {
		t.Fatal("planned slots are exactly the frequency times inside the course")
	}
	now := at("2026-10-22 10:00")
	if err := o.Blocked(now, wib()); err != nil {
		t.Fatalf("blocked = %v", err)
	}
	if err := o.Blocked(at("2026-10-23 10:00"), wib()); !errors.Is(err, domain.ErrCourseFinished) {
		t.Fatalf("finished = %v", err)
	}
	o.Held = &domain.Mark{Reason: "BP low"}
	var held *domain.OrderHeldError
	if err := o.Blocked(now, wib()); !errors.As(err, &held) || held.Reason != "BP low" {
		t.Fatalf("held = %v", err)
	}
	o.Stopped = &domain.Mark{}
	if err := o.Blocked(now, wib()); !errors.Is(err, domain.ErrOrderStopped) {
		t.Fatalf("stopped wins over held: %v", err)
	}
}

func TestShiftsNeedsSecondCheckAndAllergy(t *testing.T) {
	for hour, want := range map[int]string{0: "night", 6: "night", 7: "morning", 13: "morning", 14: "afternoon", 20: "afternoon", 21: "night", 23: "night"} {
		if got := domain.ShiftOf(hour); got != want {
			t.Errorf("hour %d = %s, want %s", hour, got, want)
		}
	}
	for _, c := range []struct {
		route, name string
		controlled  bool
		want        bool
	}{
		{"iv", "Ceftriaxone", false, true}, {"by_mouth", "Insulin glargine", false, true}, {"by_mouth", "NOVORAPID INSULIN", false, true},
		{"by_mouth", "Morphine", true, true}, {"by_mouth", "Paracetamol", false, false}, {"under_the_skin", "Heparin", false, false},
	} {
		if got := domain.NeedsSecondCheck(c.route, c.name, c.controlled); got != c.want {
			t.Errorf("%+v = %v", c, got)
		}
	}
	if hit := domain.AllergyHit([]string{"Penicillin", " "}, "Amoxicillin", "Penicillin antibiotics"); hit != "Penicillin" {
		t.Fatalf("group hit = %q", hit)
	}
	if hit := domain.AllergyHit([]string{"amoxicillin"}, "Amoxicillin 500 mg", ""); hit != "amoxicillin" {
		t.Fatalf("case-insensitive name hit = %q", hit)
	}
	if hit := domain.AllergyHit([]string{"Seafood", "x"}, "Paracetamol", "Analgesic"); hit != "" {
		t.Fatalf("no hit expected, got %q", hit)
	}
}

func TestMedOrderInputValidate(t *testing.T) {
	isID := func(s string) bool { return s == "id" }
	ok := domain.MedOrderInput{ProductID: "id", Route: "iv", Freq: "tid", QtyPerDose: 1, Days: ip(5)}
	if f := ok.Validate(isID); len(f) != 0 {
		t.Fatalf("valid input: %v", f)
	}
	bad := []struct {
		field string
		edit  func(*domain.MedOrderInput)
	}{
		{"product_id", func(m *domain.MedOrderInput) { m.ProductID = "x" }},
		{"route", func(m *domain.MedOrderInput) { m.Route = "rectal" }},
		{"freq", func(m *domain.MedOrderInput) { m.Freq = "hourly" }},
		{"qty_per_dose", func(m *domain.MedOrderInput) { m.QtyPerDose = 0 }},
		{"qty_per_dose", func(m *domain.MedOrderInput) { m.QtyPerDose = 21 }},
		{"days", func(m *domain.MedOrderInput) { m.Days = ip(0) }},
		{"days", func(m *domain.MedOrderInput) { m.Days = ip(31) }},
	}
	for _, c := range bad {
		m := ok
		c.edit(&m)
		if f := m.Validate(isID); f[c.field] == "" {
			t.Errorf("%s not rejected: %v", c.field, f)
		}
	}
	ongoing := ok
	ongoing.Days = nil
	if f := ongoing.Validate(isID); len(f) != 0 {
		t.Fatalf("ongoing: %v", f)
	}
}
