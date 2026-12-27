package domain_test

import (
	"testing"

	"github.com/sangmul/medikmu-backend/internal/maternal/domain"
)

func ip(v int) *int         { return &v }
func fp(v float64) *float64 { return &v }

func TestWeeksAndDueDate(t *testing.T) {
	for _, c := range []struct {
		lmp, on string
		weeks   int
		due     string
	}{
		{"2026-04-12", "2026-04-12", 0, "2027-01-17"},
		{"2026-04-12", "2026-04-18", 0, "2027-01-17"},
		{"2026-04-12", "2026-04-19", 1, "2027-01-17"},
		{"2026-04-12", "2026-11-24", 32, "2027-01-17"},
		{"2026-04-12", "2026-11-25", 32, "2027-01-17"},
		{"2026-04-12", "2026-11-30", 33, "2027-01-17"},
		{"2024-02-29", "2024-03-07", 1, "2024-12-05"}, // leap day
	} {
		if got := domain.WeeksOn(c.lmp, c.on); got != c.weeks {
			t.Errorf("WeeksOn(%s, %s) = %d, want %d", c.lmp, c.on, got, c.weeks)
		}
		if got := domain.DueDate(c.lmp); got != c.due {
			t.Errorf("DueDate(%s) = %s, want %s", c.lmp, got, c.due)
		}
	}
}

func TestTrimesterFollowsTheWeb(t *testing.T) {
	for w, want := range map[int]int{0: 1, 13: 1, 14: 2, 27: 2, 28: 3, 40: 3} {
		if got := domain.Trimester(w); got != want {
			t.Errorf("week %d: trimester %d, want %d", w, got, want)
		}
	}
}

func TestProgress(t *testing.T) {
	got := domain.ProgressOf([]domain.Visit{{Weeks: 8}, {Weeks: 12}, {Weeks: 20}, {Weeks: 30}})
	want := []domain.Progress{{1, 2, 2}, {2, 1, 1}, {3, 1, 3}}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("trimester %d: %+v, want %+v", i+1, got[i], want[i])
		}
	}
}

func TestRecommendedGainAtBMIBoundaries(t *testing.T) {
	for _, c := range []struct {
		bmi    float64
		lo, hi float64
		label  string
	}{
		{18.4, 12.5, 18, "underweight"}, {18.5, 11.5, 16, "normal"}, {24.9, 11.5, 16, "normal"}, {25, 7, 11.5, "overweight"},
		{29.9, 7, 11.5, "overweight"}, {30, 5, 9, "obese"}, {40, 5, 9, "obese"},
	} {
		lo, hi := domain.RecommendedGain(c.bmi)
		if lo != c.lo || hi != c.hi || domain.BMILabel(c.bmi) != c.label {
			t.Errorf("BMI %g: %g-%g %s, want %g-%g %s", c.bmi, lo, hi, domain.BMILabel(c.bmi), c.lo, c.hi, c.label)
		}
	}
	if got := domain.BMI(55, 158); got != 22 {
		t.Errorf("BMI(55, 158) = %g, want 22", got)
	}
}

func TestVisitAlerts(t *testing.T) {
	levels := func(v domain.Visit) []string {
		var out []string
		for _, a := range domain.VisitAlerts(v) {
			out = append(out, a.Level)
		}
		return out
	}
	for _, c := range []struct {
		name string
		v    domain.Visit
		want []string
	}{
		{"normal", domain.Visit{BPSys: ip(112), BPDia: ip(72), Hb: fp(11.4), FHR: ip(142), Weeks: 26}, nil},
		{"bp 139/89", domain.Visit{BPSys: ip(139), BPDia: ip(89)}, nil},
		{"bp 140/80", domain.Visit{BPSys: ip(140), BPDia: ip(80)}, []string{"warn"}},
		{"bp 120/90", domain.Visit{BPSys: ip(120), BPDia: ip(90)}, []string{"warn"}},
		{"bp 159/109", domain.Visit{BPSys: ip(159), BPDia: ip(109)}, []string{"warn"}},
		{"bp 160/100", domain.Visit{BPSys: ip(160), BPDia: ip(100)}, []string{"stop"}},
		{"bp 150/110", domain.Visit{BPSys: ip(150), BPDia: ip(110)}, []string{"stop"}},
		{"hb 11", domain.Visit{Hb: fp(11)}, nil},
		{"hb 10.9", domain.Visit{Hb: fp(10.9)}, []string{"warn"}},
		{"hb 7", domain.Visit{Hb: fp(7)}, []string{"warn"}},
		{"hb 6.9", domain.Visit{Hb: fp(6.9)}, []string{"stop"}},
		{"fhr 109 at week 20", domain.Visit{FHR: ip(109), Weeks: 20}, []string{"stop"}},
		{"fhr 109 at week 19", domain.Visit{FHR: ip(109), Weeks: 19}, nil},
		{"fhr 161 at week 30", domain.Visit{FHR: ip(161), Weeks: 30}, []string{"stop"}},
		{"fhr 110 and 160 at week 30", domain.Visit{FHR: ip(110), Weeks: 30}, nil},
		{"three at once", domain.Visit{BPSys: ip(170), BPDia: ip(100), Hb: fp(6), FHR: ip(90), Weeks: 36}, []string{"stop", "stop", "stop"}},
	} {
		got := levels(c.v)
		if len(got) != len(c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("%s: %v, want %v", c.name, got, c.want)
			}
		}
	}
}

func TestPostnatalAndNeonatalAlerts(t *testing.T) {
	n := func(v domain.Postnatal) int { return len(domain.PostnatalAlerts(v)) }
	base := domain.Postnatal{BPSys: 118, BPDia: 76, TempC: fp(36.8), Lochia: "Normal", Fundus: "Firm"}
	if n(base) != 0 {
		t.Errorf("normal visit: %v", domain.PostnatalAlerts(base))
	}
	hot := base
	hot.TempC = fp(38)
	soft := base
	soft.Fundus = "Soft"
	heavy := base
	heavy.Lochia = "Heavy"
	heavy.Signs = []string{"Heavy bleeding"} // both give the same single alert level, but two lines
	mood := base
	mood.Signs = []string{"Low mood or thoughts of self-harm"}
	for name, v := range map[string]domain.Postnatal{"fever": hot, "soft womb": soft, "heavy": heavy, "mood": mood} {
		if n(v) == 0 {
			t.Errorf("%s gave no alert", name)
		}
	}
	if a := domain.PostnatalAlerts(mood); a[0].Level != domain.LevelStop {
		t.Errorf("self-harm should stop: %v", a)
	}
	if got := domain.NeonatalAlerts(domain.Neonatal{Cord: "Dry"}); len(got) != 0 {
		t.Errorf("clean newborn: %v", got)
	}
	got := domain.NeonatalAlerts(domain.Neonatal{Cord: "Red or discharging", Signs: []string{"Convulsions", "Fast breathing"}})
	if len(got) != 2 || got[0].Level != domain.LevelStop || got[1].Level != domain.LevelWarn {
		t.Errorf("danger signs and cord: %v", got)
	}
}

func TestWindows(t *testing.T) {
	for _, c := range []struct {
		day    int
		kf, kn string
	}{{0, "KF1", "KN1"}, {2, "KF1", "KN1"}, {3, "KF2", "KN2"}, {7, "KF2", "KN2"}, {8, "KF3", "KN3"}, {28, "KF3", "KN3"}, {29, "KF4", ""}, {42, "KF4", ""}, {43, "", ""}, {-1, "", ""}} {
		if got := domain.WindowFor(domain.KFWindows, c.day); got != c.kf {
			t.Errorf("day %d: KF window %q, want %q", c.day, got, c.kf)
		}
		if got := domain.WindowFor(domain.KNWindows, c.day); got != c.kn {
			t.Errorf("day %d: KN window %q, want %q", c.day, got, c.kn)
		}
	}
	kf2 := domain.KFWindows[1] // day 3 to 7
	for _, c := range []struct {
		done  bool
		day   int
		state string
	}{{true, 4, "done"}, {true, 20, "done"}, {false, 2, "upcoming"}, {false, 3, "due"}, {false, 7, "due"}, {false, 8, "missed"}, {false, 40, "missed"}} {
		if got := domain.WindowState(kf2, c.done, c.day); got != c.state {
			t.Errorf("done=%v day %d: %s, want %s", c.done, c.day, got, c.state)
		}
	}
}

func TestBPLevelAndLiveBirth(t *testing.T) {
	if domain.BPLevel(139, 89) != "" || domain.BPLevel(140, 0) != domain.LevelWarn || domain.BPLevel(0, 110) != domain.LevelStop {
		t.Error("BPLevel thresholds")
	}
	live := domain.Pregnancy{Status: "delivered", Outcome: &domain.Outcome{Kind: "Live birth, caesarean"}}
	still := domain.Pregnancy{Status: "delivered", Outcome: &domain.Outcome{Kind: "Stillbirth"}}
	if !live.IsLiveBirth() || still.IsLiveBirth() || (domain.Pregnancy{Status: "active"}).IsLiveBirth() {
		t.Error("IsLiveBirth")
	}
	if domain.Outcomes["Stillbirth"] != "delivered" || domain.Outcomes["Miscarriage"] != "ended" {
		t.Error("outcome statuses")
	}
}

func TestANCOverdue(t *testing.T) {
	const today = "2026-12-20"
	cases := []struct {
		name      string
		week      int
		visits    int
		last, bkd string
		want      bool
	}{
		{"booked yesterday in the first trimester", 6, 0, "", "2026-12-19", false},
		{"first trimester, nothing for 6 weeks since booking", 10, 0, "", "2026-11-01", true},
		{"first trimester, visit 41 days ago", 10, 1, "2026-11-09", "2026-10-01", false},
		{"first trimester, visit 43 days ago", 10, 1, "2026-11-07", "2026-10-01", true},
		{"week 20, two visits one week ago", 20, 2, "2026-12-13", "2026-08-01", false},
		{"week 20, only one visit though recent", 20, 1, "2026-12-13", "2026-08-01", true},
		{"week 30, three visits recent", 30, 3, "2026-12-10", "2026-06-01", false},
		{"week 30, two visits recent", 30, 2, "2026-12-10", "2026-06-01", true},
		{"week 30, late booker who caught up", 30, 4, "2026-12-15", "2026-11-20", false},
		{"no dates", 8, 0, "", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := domain.ANCOverdue(c.week, c.visits, c.last, c.bkd, today); got != c.want {
				t.Errorf("ANCOverdue = %v, want %v", got, c.want)
			}
		})
	}
}
