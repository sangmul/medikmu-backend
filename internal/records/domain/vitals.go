package domain

import (
	"context"
	"fmt"
	"math"
	"time"
)

// Vitals are the measurements taken at one visit. Weight is required (dose checks need it); the rest is optional.
type Vitals struct {
	VisitID    string
	PatientID  string
	Date       string // facility-local day of the visit
	WeightKg   float64
	HeightCm   *float64
	TempC      *float64
	HRBpm      *int
	SpO2Pct    *int
	BPSys      *int
	BPDia      *int
	MeasuredAt time.Time
	MeasuredBy Person
}

// VitalsInput is a vitals set as submitted. Numbers arrive as float64 so a fractional heart rate is reported
// instead of being silently rounded.
type VitalsInput struct {
	WeightKg *float64
	HeightCm *float64
	TempC    *float64
	HRBpm    *float64
	SpO2Pct  *float64
	BPSys    *float64
	BPDia    *float64
}

// Ranges the service accepts (the web app's RANGES; the database repeats them as check constraints).
var (
	WeightRange = [2]float64{1, 250}
	HeightRange = [2]float64{30, 230}
	TempRange   = [2]float64{33, 43}
	HRRange     = [2]float64{30, 220}
	SpO2Range   = [2]float64{50, 100}
	SysRange    = [2]float64{60, 260}
	DiaRange    = [2]float64{30, 160}
)

// ValidateVitals checks the input and returns the normalized set (weight, height and temperature rounded to one
// decimal, as stored). Errors are keyed by field.
func ValidateVitals(in VitalsInput) (Vitals, map[string]string) {
	f := map[string]string{}
	var v Vitals
	if in.WeightKg == nil {
		f["weight_kg"] = "Weight is needed to work out doses."
	} else if !within(*in.WeightKg, WeightRange) {
		f["weight_kg"] = "Weight should be 1 to 250 kg."
	} else {
		v.WeightKg = round1(*in.WeightKg)
	}
	v.HeightCm = decimal(in.HeightCm, HeightRange, "height_cm", "Height should be 30 to 230 cm.", f)
	v.TempC = decimal(in.TempC, TempRange, "temp_c", "Temperature should be 33 to 43 C.", f)
	v.HRBpm = whole(in.HRBpm, HRRange, "hr_bpm", "Heart rate should be 30 to 220 bpm.", f)
	v.SpO2Pct = whole(in.SpO2Pct, SpO2Range, "spo2_pct", "SpO2 should be 50 to 100 %.", f)
	v.BPSys = whole(in.BPSys, SysRange, "bp_sys", "Systolic should be 60 to 260.", f)
	v.BPDia = whole(in.BPDia, DiaRange, "bp_dia", "Diastolic should be 30 to 160.", f)
	if (in.BPSys == nil) != (in.BPDia == nil) {
		if in.BPSys == nil {
			f["bp_sys"] = "Enter both blood pressure values or neither."
		} else {
			f["bp_dia"] = "Enter both blood pressure values or neither."
		}
	} else if v.BPSys != nil && v.BPDia != nil && *v.BPSys <= *v.BPDia {
		f["bp_sys"] = "Systolic must be higher than diastolic."
	}
	if len(f) > 0 {
		return Vitals{}, f
	}
	return v, nil
}

func within(x float64, r [2]float64) bool { return !math.IsNaN(x) && x >= r[0] && x <= r[1] }

func round1(x float64) float64 { return math.Round(x*10) / 10 }

func decimal(p *float64, r [2]float64, field, msg string, f map[string]string) *float64 {
	if p == nil {
		return nil
	}
	if !within(*p, r) {
		f[field] = msg
		return nil
	}
	v := round1(*p)
	return &v
}

func whole(p *float64, r [2]float64, field, msg string, f map[string]string) *int {
	if p == nil {
		return nil
	}
	if !within(*p, r) {
		f[field] = msg
		return nil
	}
	if *p != math.Trunc(*p) {
		f[field] = fmt.Sprintf("%s must be a whole number.", field)
		return nil
	}
	v := int(*p)
	return &v
}

// Flag levels of one reading.
const (
	FlagWatch = "watch" // yellow
	FlagHigh  = "high"  // red
	FlagLow   = "low"   // red
)

// Flags are the colour hints of a set, "" when the reading is normal or missing. They use the adult thresholds of the
// web app's flagFor; children's age-banded ranges need a clinical reviewer and are a follow-up.
type Flags struct{ BP, Temp, SpO2 string }

// FlagsFor derives the flags of a set.
func FlagsFor(v Vitals) Flags {
	var f Flags
	if v.BPSys != nil && v.BPDia != nil {
		switch {
		case *v.BPSys >= 140 || *v.BPDia >= 90:
			f.BP = FlagHigh
		case *v.BPSys >= 130 || *v.BPDia >= 80:
			f.BP = FlagWatch
		}
	}
	if v.TempC != nil {
		switch {
		case *v.TempC >= 38:
			f.Temp = FlagHigh
		case *v.TempC >= 37.5:
			f.Temp = FlagWatch
		}
	}
	if v.SpO2Pct != nil {
		switch {
		case *v.SpO2Pct < 92:
			f.SpO2 = FlagLow
		case *v.SpO2Pct < 95:
			f.SpO2 = FlagWatch
		}
	}
	return f
}

// VitalsFilter selects a patient's vitals.
type VitalsFilter struct {
	From, To string // facility-local visit dates, inclusive; "" for open
	Cursor   *Cursor
	Limit    int
}

// VitalsStore is the persistence port for vitals. Every method is scoped to a facility.
type VitalsStore interface {
	// SaveVitals inserts the set for the visit, or replaces the earlier one after copying it to the history, in one
	// transaction. created is true for the first set. The returned Vitals has Date and MeasuredBy filled.
	SaveVitals(ctx context.Context, facilityID, visitID, patientID, actorID string, v Vitals, at time.Time) (saved Vitals, created bool, err error)
	// VisitVitals returns the set of a visit, or ErrNotFound.
	VisitVitals(ctx context.Context, facilityID, visitID string) (Vitals, error)
	// PatientVitals returns up to f.Limit+1 sets newest first (by measured_at, visit id).
	PatientVitals(ctx context.Context, facilityID, patientID string, f VitalsFilter) ([]Vitals, error)
	// VitalsForVisits answers for many visits at once (no N+1); visits without vitals are absent.
	VitalsForVisits(ctx context.Context, facilityID string, visitIDs []string) (map[string]Vitals, error)
}
