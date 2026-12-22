package domain_test

import (
	"errors"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/emergency/domain"
)

func i(v int) *int         { return &v }
func f(v float64) *float64 { return &v }

func TestHintMatrix(t *testing.T) {
	tests := []struct {
		name  string
		r     domain.Reading
		level int // 0 = no hint
	}{
		{"nothing measured", domain.Reading{}, 0},
		{"normal", domain.Reading{HR: i(80), RR: i(16), SpO2: i(98), BPSys: i(120), BPDia: i(80), GCS: i(15), Temp: f(36.8)}, 0},
		{"gcs 8", domain.Reading{GCS: i(8)}, 1},
		{"gcs 9", domain.Reading{GCS: i(9)}, 2},
		{"gcs 12", domain.Reading{GCS: i(12)}, 2},
		{"gcs 13", domain.Reading{GCS: i(13)}, 0},
		{"spo2 89", domain.Reading{SpO2: i(89)}, 1},
		{"spo2 90", domain.Reading{SpO2: i(90)}, 2},
		{"spo2 93", domain.Reading{SpO2: i(93)}, 2},
		{"spo2 94", domain.Reading{SpO2: i(94)}, 0},
		{"systolic 79", domain.Reading{BPSys: i(79), BPDia: i(40)}, 1},
		{"systolic 80", domain.Reading{BPSys: i(80), BPDia: i(40)}, 2},
		{"systolic 89", domain.Reading{BPSys: i(89), BPDia: i(40)}, 2},
		{"systolic 90", domain.Reading{BPSys: i(90), BPDia: i(40)}, 0},
		{"hr 131", domain.Reading{HR: i(131)}, 2},
		{"hr 130", domain.Reading{HR: i(130)}, 0},
		{"hr 39", domain.Reading{HR: i(39)}, 2},
		{"hr 40", domain.Reading{HR: i(40)}, 0},
		{"rr 31", domain.Reading{RR: i(31)}, 2},
		{"rr 30", domain.Reading{RR: i(30)}, 0},
		{"temp 39.5", domain.Reading{Temp: f(39.5)}, 3},
		{"temp 39.4", domain.Reading{Temp: f(39.4)}, 0},
		// The first match wins, in the listed order.
		{"gcs 8 beats spo2 89", domain.Reading{GCS: i(8), SpO2: i(89)}, 1},
		{"spo2 92 beats a fever", domain.Reading{SpO2: i(92), Temp: f(40)}, 2},
		{"spo2 89 beats gcs 10", domain.Reading{GCS: i(10), SpO2: i(89)}, 1},
		{"rr 35 beats a fever", domain.Reading{RR: i(35), Temp: f(40)}, 2},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := domain.HintFor(tc.r)
			switch {
			case tc.level == 0 && h != nil:
				t.Fatalf("hint = %+v, want none", h)
			case tc.level != 0 && (h == nil || h.Level != tc.level || h.Why == ""):
				t.Fatalf("hint = %+v, want level %d", h, tc.level)
			}
		})
	}
	if h := domain.HintFor(domain.Reading{SpO2: i(88)}); h.Why != "Oxygen under 90%" {
		t.Fatalf("why = %q", h.Why)
	}
}

func TestTooLow(t *testing.T) {
	h := &domain.Hint{Level: 1}
	for chosen, want := range map[int]bool{1: false, 2: false, 3: true, 4: true, 5: true} {
		if got := domain.TooLow(chosen, h); got != want {
			t.Errorf("chosen %d with hint 1: %v, want %v", chosen, got, want)
		}
	}
	if domain.TooLow(5, nil) {
		t.Error("no hint never blocks")
	}
}

func TestOverTargetBoundary(t *testing.T) {
	tests := []struct {
		status        string
		level, waited int
		want          bool
	}{
		{domain.Waiting, 1, 0, false}, // target 0: not over until a minute has passed
		{domain.Waiting, 1, 1, true},
		{domain.Waiting, 2, 10, false}, // exactly on the target
		{domain.Waiting, 2, 11, true},
		{domain.Waiting, 3, 30, false},
		{domain.Waiting, 3, 31, true},
		{domain.Waiting, 4, 61, true},
		{domain.Waiting, 5, 120, false},
		{domain.Waiting, 5, 121, true},
		{domain.InTreatment, 1, 500, false}, // only waiting cases are over target
		{domain.Discharged, 1, 500, false},
	}
	for _, tc := range tests {
		if got := domain.OverTarget(tc.status, tc.level, tc.waited); got != tc.want {
			t.Errorf("%s level %d waited %d: %v, want %v", tc.status, tc.level, tc.waited, got, tc.want)
		}
	}
}

func TestWaitedMinutes(t *testing.T) {
	at := time.Date(2026, 10, 21, 14, 20, 0, 0, time.UTC)
	seen := at.Add(4*time.Minute + 59*time.Second)
	if got := domain.WaitedMinutes(at, nil, at.Add(10*time.Minute+30*time.Second)); got != 10 {
		t.Errorf("waiting = %d", got)
	}
	if got := domain.WaitedMinutes(at, &seen, at.Add(time.Hour)); got != 4 {
		t.Errorf("seen = %d: the wait stops when the patient is seen", got)
	}
	if got := domain.WaitedMinutes(at, nil, at.Add(-time.Minute)); got != 0 {
		t.Errorf("clock skew = %d", got)
	}
}

func TestScale(t *testing.T) {
	want := map[int][2]any{1: {"Resuscitation", 0}, 2: {"Emergent", 10}, 3: {"Urgent", 30}, 4: {"Less urgent", 60}, 5: {"Non-urgent", 120}}
	for n, w := range want {
		if domain.LevelLabel(n) != w[0] || domain.Target(n) != w[1] {
			t.Errorf("level %d = %s %d", n, domain.LevelLabel(n), domain.Target(n))
		}
	}
	if domain.ValidLevel(0) || domain.ValidLevel(6) || domain.LevelLabel(9) != "" {
		t.Error("only 1 to 5 are levels")
	}
}

func TestCheckReading(t *testing.T) {
	tests := []struct {
		name string
		r    domain.Reading
		bp   bool
		bad  string
	}{
		{"ok", domain.Reading{SpO2: i(95), GCS: i(15), BPSys: i(120), BPDia: i(80)}, false, ""},
		{"spo2 too low", domain.Reading{SpO2: i(29)}, false, "spo2"},
		{"spo2 over 100", domain.Reading{SpO2: i(101)}, false, "spo2"},
		{"gcs 2", domain.Reading{GCS: i(2)}, false, "gcs"},
		{"gcs 16", domain.Reading{GCS: i(16)}, false, "gcs"},
		{"systolic only", domain.Reading{BPSys: i(120)}, true, ""},
		{"diastolic only", domain.Reading{BPDia: i(80)}, true, ""},
		{"systolic not above diastolic", domain.Reading{BPSys: i(80), BPDia: i(80)}, false, "bp_sys"},
		{"temp 50", domain.Reading{Temp: f(50)}, false, "temp"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := domain.CheckReading(tc.r)
			var ve *domain.ValidationError
			switch {
			case tc.bp && !errors.Is(err, domain.ErrBPIncomplete):
				t.Fatalf("err = %v", err)
			case tc.bad != "" && (!errors.As(err, &ve) || ve.Fields[tc.bad] == ""):
				t.Fatalf("err = %v", err)
			case !tc.bp && tc.bad == "" && err != nil:
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestReadingEmpty(t *testing.T) {
	if !(domain.Reading{}).Empty() || !(domain.Reading{Note: "  "}).Empty() {
		t.Error("nothing measured and no note is empty")
	}
	if (domain.Reading{Note: "Febrile"}).Empty() || (domain.Reading{HR: i(0)}).Empty() {
		t.Error("a note or a number is not empty")
	}
	if (domain.Reading{Note: "Febrile"}).HasValues() {
		t.Error("a note is not a value")
	}
}
