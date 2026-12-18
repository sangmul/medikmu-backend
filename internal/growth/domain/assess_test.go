package domain_test

import (
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/growth/domain"
	"github.com/sangmul/medikmu-backend/internal/growth/who"
)

func TestCategoryLimits(t *testing.T) {
	for _, c := range []struct {
		ind  string
		z    float64
		want string
	}{
		{who.WFA, -3.01, "severely_underweight"}, {who.WFA, -3, "underweight"}, {who.WFA, -2.01, "underweight"}, {who.WFA, -2, "normal"}, {who.WFA, 1, "normal"}, {who.WFA, 1.01, "risk_of_overweight"},
		{who.LFA, -3.01, "severely_stunted"}, {who.LFA, -3, "stunted"}, {who.LFA, -2, "normal"}, {who.LFA, 3, "normal"}, {who.LFA, 3.01, "tall"},
		{who.HCFA, -2.01, "small_head"}, {who.HCFA, -2, "normal"}, {who.HCFA, 2, "normal"}, {who.HCFA, 2.01, "large_head"},
		{who.WFH, -3.01, "severely_wasted"}, {who.WFH, -2, "normal"}, {who.WFH, 1, "normal"}, {who.WFH, 1.01, "possible_risk_of_overweight"}, {who.WFH, 2, "possible_risk_of_overweight"},
		{who.WFL, 2.01, "overweight"}, {who.WFL, 3, "overweight"}, {who.WFL, 3.01, "obese"},
		{who.BFA, -2.5, "wasted"}, {who.BFA, 3.5, "obese"},
	} {
		if got := domain.CategoryOf(c.ind, c.z); got.Code != c.want {
			t.Errorf("%s z=%v: %s, want %s", c.ind, c.z, got.Code, c.want)
		}
	}
	if domain.CategoryOf(who.BFA, -2.5).Note == "" || domain.CategoryOf(who.WFA, 1.5).Note == "" || domain.CategoryOf(who.WFA, 0).Note != "" {
		t.Error("notes: BMI wasting and risk of overweight carry the regulation's note, normal carries none")
	}
}

func TestAdjustedLength(t *testing.T) {
	for _, c := range []struct {
		age   int
		cm    float64
		lying bool
		want  float64
	}{
		{730, 85, false, 85.7}, // up to day 730 the standards want length: standing is read 0.7 cm up
		{730, 85, true, 85},
		{731, 85, true, 84.3}, // from day 731 they want height: lying is read 0.7 cm down
		{731, 85, false, 85},
		{0, 50, false, 50.7},
	} {
		if got := domain.AdjustedLength(c.age, c.cm, c.lying); got != c.want {
			t.Errorf("age %d %v lying=%v: %v, want %v", c.age, c.cm, c.lying, got, c.want)
		}
	}
}

func TestAssess(t *testing.T) {
	tb, err := who.Load()
	if err != nil {
		t.Fatal(err)
	}
	f := func(v float64) *float64 { return &v }
	byInd := func(r domain.Reading) map[string]domain.Result {
		m := map[string]domain.Result{}
		for _, x := range domain.Assess(tb, r) {
			m[x.Indicator] = x
		}
		return m
	}
	// Under 2 years: weight for length; from 2 years: weight for height. Standing at 12 months is read as length +0.7.
	young := byInd(domain.Reading{AgeDays: 365, Sex: who.Male, WeightKg: f(9.6), LengthCm: f(75), HeadCm: f(46)})
	if _, ok := young[who.WFL]; !ok || young[who.WFH].Indicator != "" || young[who.LFA].Value != 75.7 || len(young) != 5 {
		t.Errorf("young: %v", young)
	}
	old := byInd(domain.Reading{AgeDays: 817, Sex: who.Female, WeightKg: f(11.8), LengthCm: f(86)})
	if _, ok := old[who.WFH]; !ok || old[who.WFL].Indicator != "" || old[who.HCFA].Indicator != "" || old[who.WFH].X != 86 {
		t.Errorf("old: %v", old)
	}
	if bmi := old[who.BFA].Value; bmi < 15.9 || bmi > 16 {
		t.Errorf("bmi = %v", bmi)
	}
	// A weight alone gives only weight for age; outside the table nothing.
	if only := byInd(domain.Reading{AgeDays: 100, Sex: who.Female, WeightKg: f(5.5)}); len(only) != 1 || only[who.WFA].Indicator == "" {
		t.Errorf("weight only: %v", only)
	}
	if got := domain.Assess(tb, domain.Reading{AgeDays: 1857, Sex: who.Female, WeightKg: f(15)}); len(got) != 0 {
		t.Errorf("past the tables: %v", got)
	}
	// A typo is flagged.
	if r := byInd(domain.Reading{AgeDays: 365, Sex: who.Female, WeightKg: f(29)}); !r[who.WFA].Flagged {
		t.Errorf("29 kg at one year not flagged: %+v", r[who.WFA])
	}
}

func TestAgeLabel(t *testing.T) {
	for days, want := range map[int]string{0: "0 hari", 30: "30 hari", 61: "2 bulan", 806: "2 tahun 2 bulan", 1096: "3 tahun"} {
		if got := domain.AgeLabel(days); got != want {
			t.Errorf("%d days: %q, want %q", days, got, want)
		}
	}
	birth := time.Date(2024, 9, 3, 0, 0, 0, 0, time.UTC)
	if got := domain.AgeDays(birth, time.Date(2026, 11, 28, 17, 0, 0, 0, time.FixedZone("x", 7*3600))); got != 816 {
		t.Errorf("age days = %d", got)
	}
}
