// Package who holds the WHO Child Growth Standards (L, M, S per day of age, or per 0.1 cm of length or height, for boys and
// girls, birth to day 1856) and the z-score arithmetic on them. The tables are generated from the same source as the web
// app's (https://www.who.int/tools/child-growth-standards/standards) so both clients and the server agree. Do not edit
// tables.json by hand.
package who

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
)

//go:embed tables.json
var raw []byte

// Day limits: the standards run from birth to day 1856 (about 61 months). Days 0 to 730 are measured as length, from 731 as height.
const (
	MaxDay         = 1856
	LengthUntilDay = 730
)

// Sex is M or F.
type Sex string

// Sexes.
const (
	Male   Sex = "M"
	Female Sex = "F"
)

// Indicator codes.
const (
	WFA  = "wfa"  // weight for age
	LFA  = "lfa"  // length/height for age
	WFL  = "wfl"  // weight for length (under 2 years)
	WFH  = "wfh"  // weight for height (2 years and above)
	BFA  = "bfa"  // BMI for age
	HCFA = "hcfa" // head circumference for age
)

// Indicators lists every indicator code.
var Indicators = []string{WFA, LFA, WFL, WFH, BFA, HCFA}

// LMS are the parameters of one row.
type LMS struct{ L, M, S float64 }

type table struct {
	start, step float64
	l, m, s     []float64
}

// Tables are the parsed standards. Build them once with Load and share them: they are read-only.
type Tables struct{ t map[string]table }

// Load parses the embedded tables.
func Load() (*Tables, error) {
	var in map[string]struct {
		Start float64 `json:"start"`
		Step  float64 `json:"step"`
		N     int     `json:"n"`
		Data  string  `json:"data"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, fmt.Errorf("decode WHO tables: %w", err)
	}
	out := &Tables{t: make(map[string]table, len(in))}
	for name, t := range in {
		rows := strings.Split(t.Data, ";")
		if len(rows) != t.N {
			return nil, fmt.Errorf("WHO table %s has %d rows, want %d", name, len(rows), t.N)
		}
		tb := table{start: t.Start, step: t.Step, l: make([]float64, len(rows)), m: make([]float64, len(rows)), s: make([]float64, len(rows))}
		for i, r := range rows {
			parts := strings.Split(r, ",")
			if len(parts) != 3 {
				return nil, fmt.Errorf("WHO table %s row %d is malformed", name, i)
			}
			for j, dst := range []*[]float64{&tb.l, &tb.m, &tb.s} {
				v, err := strconv.ParseFloat(parts[j], 64)
				if err != nil {
					return nil, fmt.Errorf("WHO table %s row %d: %w", name, i, err)
				}
				(*dst)[i] = v
			}
		}
		out.t[name] = tb
	}
	return out, nil
}

func key(ind string, sex Sex) string {
	if sex == Male {
		return ind + "_boys"
	}
	return ind + "_girls"
}

// Range is the first and last key (day or cm) of an indicator's table for the sex.
func (t *Tables) Range(ind string, sex Sex) (from, to float64, ok bool) {
	tb, ok := t.t[key(ind, sex)]
	if !ok {
		return 0, 0, false
	}
	return tb.start, tb.start + tb.step*float64(len(tb.m)-1), true
}

// At returns L, M and S at an age in days, or at a length in cm (between the 0.1 cm rows it interpolates). ok is false
// outside the table.
func (t *Tables) At(ind string, sex Sex, x float64) (LMS, bool) {
	tb, ok := t.t[key(ind, sex)]
	if !ok || math.IsNaN(x) || math.IsInf(x, 0) {
		return LMS{}, false
	}
	n := len(tb.m)
	pos := (x - tb.start) / tb.step
	if pos < -1e-9 || pos > float64(n-1)+1e-9 {
		return LMS{}, false
	}
	if tb.step == 1 {
		i := int(math.Round(pos))
		return LMS{tb.l[i], tb.m[i], tb.s[i]}, true
	}
	i0 := min(int(math.Floor(pos+1e-9)), n-2)
	f := math.Min(math.Max(pos-float64(i0), 0), 1)
	mix := func(a []float64) float64 { return a[i0] + (a[i0+1]-a[i0])*f }
	return LMS{mix(tb.l), mix(tb.m), mix(tb.s)}, true
}

// SDValue is the value on the curve k standard deviations from the median.
func SDValue(p LMS, k float64) float64 {
	if p.L != 0 {
		return p.M * math.Pow(1+p.L*p.S*k, 1/p.L)
	}
	return p.M * math.Exp(p.S*k)
}

// Z is the WHO z-score. Beyond 3 SD the value is placed on a straight line extended from the 2 to 3 SD step, so the score
// does not run away on a skewed curve. Where L is 1 (length and head circumference) the two methods are the same.
func Z(y float64, p LMS) float64 {
	var z float64
	if p.L != 0 {
		z = (math.Pow(y/p.M, p.L) - 1) / (p.L * p.S)
	} else {
		z = math.Log(y/p.M) / p.S
	}
	switch {
	case z > 3:
		s3, s2 := SDValue(p, 3), SDValue(p, 2)
		return 3 + (y-s3)/(s3-s2)
	case z < -3:
		s3, s2 := SDValue(p, -3), SDValue(p, -2)
		return -3 + (y-s3)/(s2-s3)
	}
	return z
}
