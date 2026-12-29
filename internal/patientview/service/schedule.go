package service

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/sangmul/medikmu-backend/internal/patientview/domain"
)

// RxValidDays is how long a prescription can be collected and refilled after it is signed.
const RxValidDays = 30

var perDayRe = regexp.MustCompile(`(\d{1,2})\s*(x|×|kali|times)`)

// PerDay is how many doses a day a line asks for: the doctor's number, else the "3x sehari" in the frequency, else one.
func PerDay(it domain.RxItem) int {
	if it.DosesPerDay > 0 {
		return min(it.DosesPerDay, 24)
	}
	f := strings.ToLower(it.Frequency)
	if m := perDayRe.FindStringSubmatch(f); m != nil {
		var n int
		_, _ = fmt.Sscanf(m[1], "%d", &n)
		if n >= 1 {
			return min(n, 24)
		}
	}
	for word, n := range map[string]int{"sekali": 1, "once": 1, "dua kali": 2, "twice": 2, "tiga kali": 3, "empat kali": 4} {
		if strings.Contains(f, word) {
			return n
		}
	}
	return 1
}

// DoseTimes are the clock times of the doses of one day: 1x is the morning (the evening when the line says night),
// 2x 07:00 and 19:00, 3x 07:00, 13:00 and 19:00, 4x 06:00, 12:00, 18:00 and 22:00, more are spread from 06:00 to 22:00.
func DoseTimes(perDay int, frequency string) []string {
	f := strings.ToLower(frequency)
	switch {
	case perDay <= 1:
		if strings.Contains(f, "malam") || strings.Contains(f, "night") || strings.Contains(f, "bedtime") {
			return []string{"19:00"}
		}
		return []string{"07:00"}
	case perDay == 2:
		return []string{"07:00", "19:00"}
	case perDay == 3:
		return []string{"07:00", "13:00", "19:00"}
	case perDay == 4:
		return []string{"06:00", "12:00", "18:00", "22:00"}
	}
	out := make([]string, perDay)
	span := 16 * 60
	for i := range out {
		m := 6*60 + span*i/(perDay-1)
		out[i] = fmt.Sprintf("%02d:%02d", m/60, m%60)
	}
	return out
}

// Course is the span of days a line is taken: from the day it was signed for DurationDays (RxValidDays when the
// duration is not a number of days, as for "as needed").
type Course struct {
	Start time.Time // midnight UTC of the facility-local day of signing
	Days  int
}

// CourseOf returns the course of a line of a prescription signed on the local day signedDay.
func CourseOf(signedDay string, it domain.RxItem) (Course, bool) {
	start, err := time.Parse(time.DateOnly, signedDay)
	if err != nil {
		return Course{}, false
	}
	days := it.DurationDays
	if days <= 0 || it.AsNeeded {
		days = RxValidDays
	}
	return Course{Start: start, Days: days}, true
}

// Day is the 1-based day of the course that date falls on, 0 outside it.
func (c Course) Day(date time.Time) int {
	n := int(date.Sub(c.Start).Hours()/24) + 1
	if n < 1 || n > c.Days {
		return 0
	}
	return n
}

// DoseID is the stable id of one occurrence: the line, the local date and the time. It is opaque to the client.
func DoseID(itemID, date, clock string) string {
	return itemID + "~" + strings.ReplaceAll(date, "-", "") + "~" + strings.ReplaceAll(clock, ":", "")
}

// ParseDoseID is the inverse of DoseID.
func ParseDoseID(id string) (itemID, date, clock string, ok bool) {
	parts := strings.Split(id, "~")
	if len(parts) != 3 || !uuidRe.MatchString(parts[0]) || len(parts[1]) != 8 || len(parts[2]) != 4 {
		return "", "", "", false
	}
	d, err := time.Parse("20060102", parts[1])
	if err != nil {
		return "", "", "", false
	}
	c, err := time.Parse("1504", parts[2])
	if err != nil {
		return "", "", "", false
	}
	return parts[0], d.Format(time.DateOnly), c.Format("15:04"), true
}

// PatientStatus folds the facility's statuses into the patient app's: issued, ready_to_collect, collected, expired,
// cancelled. A prescription not collected after RxValidDays days is expired.
func PatientStatus(rx domain.Rx, signedDay, today string) string {
	switch rx.Status {
	case domain.RxVoid:
		return "cancelled"
	case domain.RxCollected:
		return "collected"
	}
	if today > validUntil(signedDay) {
		return "expired"
	}
	if rx.Status == domain.RxReadyForPickup {
		return "ready_to_collect"
	}
	return "issued"
}

func validUntil(signedDay string) string {
	d, err := time.Parse(time.DateOnly, signedDay)
	if err != nil {
		return ""
	}
	return d.AddDate(0, 0, RxValidDays).Format(time.DateOnly)
}
