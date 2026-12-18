package domain

import (
	"fmt"
	"math"
	"time"

	"github.com/sangmul/medikmu-backend/internal/growth/who"
)

// Tones of a category.
const (
	ToneRed     = "red"
	ToneAmber   = "amber"
	ToneGreen   = "green"
	ToneBlue    = "blue"
	ToneNeutral = "neutral"
)

// Category is a nutritional status. Code is stable (the client maps it), Label and Note are display text.
type Category struct {
	Code  string
	Label string
	Tone  string
	// Note is the guidance printed under the table of the regulation for this category ("" when there is none).
	Note string
}

// Labels and units of the indicators.
var (
	IndicatorLabel = map[string]string{
		who.WFA: "Weight for age", who.LFA: "Length/height for age", who.WFL: "Weight for length",
		who.WFH: "Weight for height", who.BFA: "BMI for age", who.HCFA: "Head circumference for age",
	}
	IndicatorUnit = map[string]string{who.WFA: "kg", who.LFA: "cm", who.WFL: "kg", who.WFH: "kg", who.BFA: "kg/m2", who.HCFA: "cm"}
)

// FlagLimits are the WHO limits beyond which a value is more likely a mistake than a real child.
var FlagLimits = map[string][2]float64{
	who.WFA: {-6, 5}, who.LFA: {-6, 6}, who.WFL: {-5, 5}, who.WFH: {-5, 5}, who.BFA: {-5, 5}, who.HCFA: {-5, 5},
}

// Footnotes 1 to 3 of the appendix of Permenkes 2/2020, paraphrased.
const (
	noteRisk = "This child may have a growth problem. Confirm with weight-for-length/height or BMI-for-age (Permenkes 2/2020, note 1)."
	noteTall = "Very tall. Usually not a problem unless a hormone disorder is possible. Refer to a paediatrician if one is suspected, for example a child very tall for age whose parents are of normal height (note 2)."
	noteBMI  = "BMI-for-age names severe and moderate malnutrition, but the diagnosis of malnutrition follows weight-for-length/height, as in the guideline for managing severe malnutrition (note 3)."
)

// CategoryOf classifies a z-score: the limits of "Kategori dan Ambang Batas Status Gizi Anak", the appendix of Permenkes
// 2/2020 (Standar Antropometri Anak). Head circumference is not in the regulation: the common WHO limit of 2 SD is used.
// The limits themselves belong to the category of the higher band's lower neighbour (z = -2 is not stunted, z = 1 is
// normal for weight), exactly as the web app does it.
func CategoryOf(ind string, z float64) Category {
	switch ind {
	case who.WFA:
		switch {
		case z < -3:
			return Category{"severely_underweight", "Severely underweight", ToneRed, ""}
		case z < -2:
			return Category{"underweight", "Underweight", ToneAmber, ""}
		case z <= 1:
			return Category{"normal", "Normal", ToneGreen, ""}
		}
		return Category{"risk_of_overweight", "Risk of overweight", ToneAmber, noteRisk}
	case who.LFA:
		switch {
		case z < -3:
			return Category{"severely_stunted", "Severely stunted", ToneRed, ""}
		case z < -2:
			return Category{"stunted", "Stunted", ToneAmber, ""}
		case z <= 3:
			return Category{"normal", "Normal", ToneGreen, ""}
		}
		return Category{"tall", "Tall", ToneBlue, noteTall}
	case who.HCFA:
		switch {
		case z < -2:
			return Category{"small_head", "Small head for age", ToneAmber, ""}
		case z <= 2:
			return Category{"normal", "Normal", ToneGreen, ""}
		}
		return Category{"large_head", "Large head for age", ToneAmber, ""}
	}
	note := ""
	if ind == who.BFA {
		note = noteBMI
	}
	switch {
	case z < -3:
		return Category{"severely_wasted", "Severely wasted", ToneRed, note}
	case z < -2:
		return Category{"wasted", "Wasted", ToneAmber, note}
	case z <= 1:
		return Category{"normal", "Normal", ToneGreen, ""}
	case z <= 2:
		return Category{"possible_risk_of_overweight", "Possible risk of overweight", ToneAmber, ""}
	case z <= 3:
		return Category{"overweight", "Overweight", ToneAmber, ""}
	}
	return Category{"obese", "Obese", ToneRed, ""}
}

// Reading is what was measured on one day. A nil field was not measured.
type Reading struct {
	AgeDays  int
	Sex      who.Sex
	WeightKg *float64
	// LengthCm is as measured, in the position given by Lying.
	LengthCm *float64
	HeadCm   *float64
	// Lying: measured lying down. A child up to 730 days is measured lying down, an older one standing.
	Lying bool
}

// Result is one indicator of a reading.
type Result struct {
	Indicator string
	Label     string
	Value     float64
	Unit      string
	Z         float64
	Category  Category
	// Flagged: the z-score is outside the WHO limit, so probably a measuring or typing mistake.
	Flagged bool
	// X is the length or height (cm) the weight-for-length/height was read at; 0 for the other indicators.
	X float64
}

func round1(v float64) float64 { return math.Round(v*10) / 10 }

// AdjustedLength is the length in the position the standards want: WHO says length is 0.7 cm more than height; up to day
// 730 the standards want length, from day 731 height.
func AdjustedLength(ageDays int, lengthCm float64, lying bool) float64 {
	wantLength := ageDays <= who.LengthUntilDay
	switch {
	case wantLength && !lying:
		return round1(lengthCm + 0.7)
	case !wantLength && lying:
		return round1(lengthCm - 0.7)
	}
	return lengthCm
}

// Assess works out every indicator the reading allows. Outside 0..1856 days it returns nothing.
func Assess(t *who.Tables, r Reading) []Result {
	if r.AgeDays < 0 || r.AgeDays > who.MaxDay {
		return nil
	}
	var out []Result
	push := func(ind string, value, x float64, at float64) {
		p, ok := t.At(ind, r.Sex, at)
		if !ok {
			return
		}
		z := who.Z(value, p)
		lim := FlagLimits[ind]
		out = append(out, Result{Indicator: ind, Label: IndicatorLabel[ind], Value: value, Unit: IndicatorUnit[ind], Z: z,
			Category: CategoryOf(ind, z), Flagged: z < lim[0] || z > lim[1], X: x})
	}
	age := float64(r.AgeDays)
	var length *float64
	if r.LengthCm != nil {
		l := AdjustedLength(r.AgeDays, *r.LengthCm, r.Lying)
		length = &l
	}
	if r.WeightKg != nil {
		push(who.WFA, *r.WeightKg, 0, age)
	}
	if length != nil {
		push(who.LFA, *length, 0, age)
	}
	if r.WeightKg != nil && length != nil {
		ind := who.WFH
		if r.AgeDays <= who.LengthUntilDay {
			ind = who.WFL
		}
		push(ind, *r.WeightKg, *length, *length)
		push(who.BFA, *r.WeightKg/((*length/100)*(*length/100)), 0, age)
	}
	if r.HeadCm != nil {
		push(who.HCFA, *r.HeadCm, 0, age)
	}
	return out
}

// AgeDays is the age in whole days on a date.
func AgeDays(birth, on time.Time) int {
	b := time.Date(birth.Year(), birth.Month(), birth.Day(), 0, 0, 0, 0, time.UTC)
	o := time.Date(on.Year(), on.Month(), on.Day(), 0, 0, 0, 0, time.UTC)
	return int(math.Round(o.Sub(b).Hours() / 24))
}

// AgeLabel is the age in words (Indonesian): days under a month, months under two years, then years and months.
func AgeLabel(days int) string {
	if days < 31 {
		return fmt.Sprintf("%d hari", days)
	}
	months := int(math.Floor(float64(days) / 30.4375))
	if months < 24 {
		return fmt.Sprintf("%d bulan", months)
	}
	y, m := months/12, months%12
	if m == 0 {
		return fmt.Sprintf("%d tahun", y)
	}
	return fmt.Sprintf("%d tahun %d bulan", y, m)
}
