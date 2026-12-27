package domain

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
)

// Dates are YYYY-MM-DD strings, compared as strings (they sort).

func dayNo(iso string) int {
	t, err := time.Parse(time.DateOnly, iso)
	if err != nil {
		return 0
	}
	return int(t.Unix() / 86400)
}

// ValidDate reports whether v is a YYYY-MM-DD date.
func ValidDate(v string) bool {
	_, err := time.Parse(time.DateOnly, v)
	return err == nil
}

// AddDays adds days to a date.
func AddDays(iso string, n int) string {
	t, err := time.Parse(time.DateOnly, iso)
	if err != nil {
		return ""
	}
	return t.AddDate(0, 0, n).Format(time.DateOnly)
}

// DaysBetween is the whole days from a to b (negative when b is earlier).
func DaysBetween(a, b string) int { return dayNo(b) - dayNo(a) }

// WeeksOn is the completed weeks of pregnancy on a day, from the last period.
func WeeksOn(lmp, on string) int {
	d := DaysBetween(lmp, on)
	if d < 0 {
		return -((-d + 6) / 7)
	}
	return d / 7
}

// DueDate is the estimated due date: 280 days after the last period (Naegele).
func DueDate(lmp string) string { return AddDays(lmp, 280) }

// Trimester follows the web: weeks 0-13, 14-27, 28 and up.
func Trimester(weeks int) int {
	switch {
	case weeks < 14:
		return 1
	case weeks < 28:
		return 2
	}
	return 3
}

// RequiredVisits per trimester (the national standard asks for 6 in all).
var RequiredVisits = map[int]int{1: 2, 2: 1, 3: 3}

// VisitsTotal is the number of antenatal visits the standard asks for.
const VisitsTotal = 6

// Progress is the visits done against the required ones in a trimester.
type Progress struct{ Trimester, Done, Required int }

// ProgressOf counts visits per trimester.
func ProgressOf(visits []Visit) []Progress {
	out := make([]Progress, 3)
	for t := 1; t <= 3; t++ {
		out[t-1] = Progress{Trimester: t, Required: RequiredVisits[t]}
	}
	for _, v := range visits {
		out[Trimester(v.Weeks)-1].Done++
	}
	return out
}

// ANCMaxGapDays is how long an active pregnancy may go without an antenatal visit (or since its booking) before it is overdue.
const ANCMaxGapDays = 42

// ANCOverdue reports whether an active pregnancy is behind on antenatal care: fewer visits than the standard asks for by the end of the
// previous trimester (RequiredVisits, cumulative), or more than ANCMaxGapDays since the last visit, or since the booking when there is none.
func ANCOverdue(week, visits int, lastVisit, bookedOn, today string) bool {
	need := 0
	for t := 1; t < Trimester(week); t++ {
		need += RequiredVisits[t]
	}
	if visits < need {
		return true
	}
	ref := lastVisit
	if ref == "" {
		ref = bookedOn
	}
	return ref != "" && DaysBetween(ref, today) > ANCMaxGapDays
}

// RiskFactors are the fixed risk list of a booking.
var RiskFactors = []string{"Age under 20", "Age over 35", "Previous caesarean", "Previous miscarriage or stillbirth", "High blood pressure", "Diabetes", "Anaemia", "Twins", "Bleeding in this pregnancy", "Short stature (under 145 cm)"}

// Alert is what the readings of a visit mean. Staff wording: the patient app has its own plain-language lines.
type Alert struct{ Level, Text string }

// Alert levels.
const (
	LevelWarn = "warn"
	LevelStop = "stop"
)

func in(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

// BPLevel classifies a blood pressure: "" normal, warn from 140/90, stop from 160/110.
func BPLevel(sys, dia int) string {
	switch {
	case sys >= 160 || dia >= 110:
		return LevelStop
	case sys >= 140 || dia >= 90:
		return LevelWarn
	}
	return ""
}

// HbLevel: "" at 11 and over, warn under 11, stop under 7.
func HbLevel(hb float64) string {
	switch {
	case hb < 7:
		return LevelStop
	case hb < 11:
		return LevelWarn
	}
	return ""
}

// FHRLevel: stop outside 110-160 from week 20.
func FHRLevel(fhr, weeks int) string {
	if weeks >= 20 && (fhr < 110 || fhr > 160) {
		return LevelStop
	}
	return ""
}

// VisitAlerts are the staff alerts of an antenatal visit (the web's visitAlerts). The doctor decides what to do.
func VisitAlerts(v Visit) []Alert {
	out := []Alert{}
	if v.BPSys != nil {
		switch BPLevel(*v.BPSys, in(v.BPDia)) {
		case LevelStop:
			out = append(out, Alert{LevelStop, "Blood pressure is severely high. Refer now: risk of eclampsia."})
		case LevelWarn:
			out = append(out, Alert{LevelWarn, "Blood pressure 140/90 or more: check for pre-eclampsia (urine protein)."})
		}
	}
	if v.Hb != nil {
		switch HbLevel(*v.Hb) {
		case LevelStop:
			out = append(out, Alert{LevelStop, "Haemoglobin under 7 g/dL: severe anaemia. Refer."})
		case LevelWarn:
			out = append(out, Alert{LevelWarn, "Haemoglobin under 11 g/dL: anaemia. Start iron and review."})
		}
	}
	if v.FHR != nil && FHRLevel(*v.FHR, v.Weeks) != "" {
		out = append(out, Alert{LevelStop, "Fetal heart rate outside 110 to 160. Check again, refer if it stays."})
	}
	return out
}

// BMILabel and the recommended gain follow the IOM table.
func BMILabel(bmi float64) string {
	switch {
	case bmi < 18.5:
		return "underweight"
	case bmi < 25:
		return "normal"
	case bmi < 30:
		return "overweight"
	}
	return "obese"
}

// BMI of a weight in kg and a height in cm, to one decimal.
func BMI(kg, cm float64) float64 {
	m := cm / 100
	return math.Round(kg/(m*m)*10) / 10
}

// RecommendedGain is the IOM range of total weight gain in kg for a pre-pregnancy BMI.
func RecommendedGain(bmi float64) (lo, hi float64) {
	switch {
	case bmi < 18.5:
		return 12.5, 18
	case bmi < 25:
		return 11.5, 16
	case bmi < 30:
		return 7, 11.5
	}
	return 5, 9
}

// ---- postnatal (KF) ----

// Window is a visit window in days since the birth (day 0).
type Window struct {
	Code, Label string
	From, To    int
}

// KFWindows: Buku KIA 2024. KF1 6 to 48 hours (the birth hour is not kept, so day 0 to 2).
var KFWindows = []Window{{"KF1", "6 to 48 hours", 0, 2}, {"KF2", "day 3 to 7", 3, 7}, {"KF3", "day 8 to 28", 8, 28}, {"KF4", "day 29 to 42", 29, 42}}

// KNWindows: Permenkes 6/2024.
var KNWindows = []Window{{"KN1", "6 to 48 hours", 0, 2}, {"KN2", "day 3 to 7", 3, 7}, {"KN3", "day 8 to 28", 8, 28}}

// Periods after birth.
const (
	PostnatalDays = 42
	NeonatalDays  = 28
)

// WindowFor is the window code of a day since birth, "" outside every window.
func WindowFor(ws []Window, day int) string {
	for _, w := range ws {
		if day >= w.From && day <= w.To {
			return w.Code
		}
	}
	return ""
}

// Visit states.
const (
	StateDone     = "done"
	StateDue      = "due"
	StateMissed   = "missed"
	StateUpcoming = "upcoming"
)

// WindowState: done when a visit fell inside, missed when its days have passed, due inside the days, else upcoming.
func WindowState(w Window, doneIn bool, day int) string {
	switch {
	case doneIn:
		return StateDone
	case day > w.To:
		return StateMissed
	case day >= w.From:
		return StateDue
	}
	return StateUpcoming
}

// Lists the postnatal and newborn forms accept.
var (
	Lochia  = []string{"Normal", "Heavy", "Foul smelling"}
	Fundus  = []string{"Firm", "Soft"}
	Feeding = []string{"Breast milk only", "Breast milk and formula", "Formula only"}
	Cords   = []string{"Dry", "Moist", "Red or discharging"}

	PostnatalSigns = []string{"Heavy bleeding", "Fever", "Severe headache or blurred vision", "Swollen painful leg", "Breast pain with redness", "Low mood or thoughts of self-harm", "Wound opening or pus"}
	NeonatalSigns  = []string{"Cannot feed well", "Convulsions", "Fast breathing", "Severe chest indrawing", "Fever or low body temperature", "Moves only when touched or not at all", "Yellow palms or soles", "Pus from the eyes", "Skin pustules"}
	GivenNow       = []string{"Vitamin K1", "Hepatitis B0"}

	// BirthCareKeys in display order.
	BirthCareKeys   = []string{"cord", "imd", "vitK1", "eye", "hepB0"}
	BirthCareLabels = map[string]string{"cord": "Cord cut and cord care", "imd": "Early breastfeeding initiation (IMD)", "vitK1": "Vitamin K1 injection", "eye": "Antibiotic eye ointment or drops", "hepB0": "Hepatitis B0 injection"}
	// Screenings of a newborn.
	ScreeningKeys = []string{"thyroid", "heart"}
)

// PostnatalAlerts are the staff alerts of a KF visit (the web's visitAlerts).
func PostnatalAlerts(v Postnatal) []Alert {
	out := []Alert{}
	switch BPLevel(v.BPSys, v.BPDia) {
	case LevelStop:
		out = append(out, Alert{LevelStop, "Blood pressure is severely high after birth. Refer now."})
	case LevelWarn:
		out = append(out, Alert{LevelWarn, "Blood pressure 140/90 or more: check for postpartum pre-eclampsia."})
	}
	if v.TempC != nil && *v.TempC >= 38 {
		out = append(out, Alert{LevelWarn, "Fever of 38 °C or more: look for infection of the womb, wound, breast or urine."})
	}
	if v.Lochia == "Heavy" || slices.Contains(v.Signs, "Heavy bleeding") {
		out = append(out, Alert{LevelStop, "Heavy bleeding. Check the womb is firm, and refer if it continues."})
	}
	if v.Lochia == "Foul smelling" {
		out = append(out, Alert{LevelWarn, "Foul-smelling discharge: likely womb infection. Start treatment or refer."})
	}
	if v.Fundus == "Soft" {
		out = append(out, Alert{LevelWarn, "The womb is soft: massage, and watch for bleeding."})
	}
	if slices.Contains(v.Signs, "Low mood or thoughts of self-harm") {
		out = append(out, Alert{LevelStop, "Thoughts of self-harm. Do not leave her alone: see the doctor now."})
	}
	return out
}

// NeonatalAlerts are the staff alerts of a KN visit.
func NeonatalAlerts(v Neonatal) []Alert {
	out := []Alert{}
	if len(v.Signs) > 0 {
		out = append(out, Alert{LevelStop, fmt.Sprintf("Danger sign: %s. Treat or refer the same day.", strings.ToLower(strings.Join(v.Signs, ", ")))})
	}
	if v.Cord == "Red or discharging" {
		out = append(out, Alert{LevelWarn, "The cord is red or discharging: look for infection."})
	}
	return out
}

// IsLiveBirth reports whether the outcome is a live birth.
func (p Pregnancy) IsLiveBirth() bool {
	return p.Status == StatusDelivered && p.Outcome != nil && strings.HasPrefix(p.Outcome.Kind, "Live birth")
}
