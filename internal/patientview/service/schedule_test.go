package service_test

import (
	"reflect"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/patientview/domain"
	"github.com/sangmul/medikmu-backend/internal/patientview/service"
)

func TestDoseTimes(t *testing.T) {
	for _, c := range []struct {
		name string
		item domain.RxItem
		want []string
	}{
		{"3x daily from the text", domain.RxItem{Frequency: "3x sehari"}, []string{"07:00", "13:00", "19:00"}},
		{"3 times a day", domain.RxItem{Frequency: "3 times a day"}, []string{"07:00", "13:00", "19:00"}},
		{"1x at night", domain.RxItem{Frequency: "1x sehari (malam)"}, []string{"19:00"}},
		{"1x in the morning", domain.RxItem{Frequency: "1x sehari"}, []string{"07:00"}},
		{"twice", domain.RxItem{Frequency: "dua kali sehari"}, []string{"07:00", "19:00"}},
		{"the doctor's number wins", domain.RxItem{Frequency: "1x sehari", DosesPerDay: 4}, []string{"06:00", "12:00", "18:00", "22:00"}},
		{"six a day is spread", domain.RxItem{DosesPerDay: 6}, []string{"06:00", "09:12", "12:24", "15:36", "18:48", "22:00"}},
		{"nothing said: once", domain.RxItem{Frequency: "sesuai anjuran"}, []string{"07:00"}},
	} {
		if got := service.DoseTimes(service.PerDay(c.item), c.item.Frequency); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

func TestCourse(t *testing.T) {
	item := domain.RxItem{DurationDays: 3}
	c, ok := service.CourseOf("2026-11-28", item)
	if !ok {
		t.Fatal("no course")
	}
	day := func(s string) time.Time { d, _ := time.Parse(time.DateOnly, s); return d }
	for date, want := range map[string]int{"2026-11-27": 0, "2026-11-28": 1, "2026-11-30": 3, "2026-12-01": 0} {
		if got := c.Day(day(date)); got != want {
			t.Errorf("day of %s = %d, want %d", date, got, want)
		}
	}
	// A line without a number of days (as needed) lasts as long as the prescription is valid.
	if c, _ := service.CourseOf("2026-11-28", domain.RxItem{AsNeeded: true, DurationDays: 3}); c.Days != service.RxValidDays {
		t.Errorf("as needed days = %d", c.Days)
	}
	if _, ok := service.CourseOf("garbage", item); ok {
		t.Error("garbage date accepted")
	}
}

func TestDoseID(t *testing.T) {
	item := "5723fb61-4d2b-481f-9f75-391bc9ca4ea0"
	id := service.DoseID(item, "2026-11-29", "19:00")
	i, d, c, ok := service.ParseDoseID(id)
	if !ok || i != item || d != "2026-11-29" || c != "19:00" {
		t.Errorf("round trip: %q %q %q %v", i, d, c, ok)
	}
	for _, bad := range []string{"", "junk", item, item + "~20261129", item + "~20261345~1900", item + "~20261129~2599", "x~20261129~1900"} {
		if _, _, _, ok := service.ParseDoseID(bad); ok {
			t.Errorf("%q parsed", bad)
		}
	}
}

func TestPatientStatus(t *testing.T) {
	for _, c := range []struct{ status, today, want string }{
		{domain.RxSigned, "2026-11-29", "issued"},
		{domain.RxSentToPharmacy, "2026-11-29", "issued"},
		{domain.RxPreparing, "2026-11-29", "issued"},
		{domain.RxReturnedToDoctor, "2026-11-29", "issued"},
		{domain.RxReadyForPickup, "2026-11-29", "ready_to_collect"},
		{domain.RxReadyForPickup, "2026-12-28", "ready_to_collect"},
		{domain.RxReadyForPickup, "2026-12-29", "expired"},
		{domain.RxCollected, "2027-06-01", "collected"},
		{domain.RxVoid, "2026-11-29", "cancelled"},
	} {
		if got := service.PatientStatus(domain.Rx{Status: c.status}, "2026-11-28", c.today); got != c.want {
			t.Errorf("%s on %s = %s, want %s", c.status, c.today, got, c.want)
		}
	}
}
