package domain_test

import (
	"errors"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/inpatient/domain"
)

func TestBedName(t *testing.T) {
	for i, want := range map[int]string{0: "A-01", 9: "A-10", 10: "B-01", 29: "C-10"} {
		if got := domain.BedName(i); got != want {
			t.Errorf("BedName(%d) = %s, want %s", i, got, want)
		}
	}
	if domain.BedWard(10) != "B" || domain.BedWard(29) != "C" {
		t.Error("BedWard wrong")
	}
}

func TestStayDayAroundMidnightJakarta(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Jakarta")
	tests := []struct {
		name     string
		admitted string
		now      string
		want     int
	}{
		{"same day", "2026-10-01T01:00:00+07:00", "2026-10-01T23:59:00+07:00", 1},
		{"after local midnight", "2026-10-01T23:59:00+07:00", "2026-10-02T00:01:00+07:00", 2},
		// 17:30 UTC is 00:30 WIB the next day: the UTC date is still the 1st but the local day has turned.
		{"utc date differs from local", "2026-10-01T10:00:00+07:00", "2026-10-01T17:30:00Z", 2},
		{"seventh day", "2026-10-01T08:00:00+07:00", "2026-10-07T20:00:00+07:00", 7},
		{"eighth day", "2026-10-01T08:00:00+07:00", "2026-10-08T00:00:00+07:00", 8},
		{"clock skew never goes below one", "2026-10-02T08:00:00+07:00", "2026-10-01T08:00:00+07:00", 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := time.Parse(time.RFC3339, tc.admitted)
			n, _ := time.Parse(time.RFC3339, tc.now)
			got := domain.StayDay(a, n, loc)
			if got != tc.want {
				t.Fatalf("StayDay = %d, want %d", got, tc.want)
			}
		})
	}
	if !domain.NearLimit(7) || domain.NearLimit(6) || domain.NearLimit(8) || !domain.OverStay(8) || domain.OverStay(7) {
		t.Error("limit rules wrong")
	}
}

func beds(n int, busy ...int) []domain.Bed {
	out := make([]domain.Bed, n)
	for i := range out {
		out[i] = domain.Bed{Ordinal: i, Status: domain.StatusAvailable}
	}
	for _, b := range busy {
		out[b].Status = domain.StatusOccupied
	}
	return out
}

func TestPlanResize(t *testing.T) {
	tests := []struct {
		name    string
		current []domain.Bed
		count   int
		add     int
		remove  int
		min     int // >0 means a BedsInUseError
	}{
		{"grow from none", nil, 12, 12, 0, 0},
		{"same", beds(5), 5, 0, 0, 0},
		{"shrink free beds", beds(10), 4, 0, 6, 0},
		{"shrink to zero", beds(3), 0, 0, 3, 0},
		{"occupied bed blocks", beds(10, 7), 5, 0, 0, 8},
		{"occupied below the cut is fine", beds(10, 2), 5, 0, 5, 0},
		{"cleaning bed blocks", append(beds(5)[:4], domain.Bed{Ordinal: 4, Status: domain.StatusCleaning}), 4, 0, 0, 5},
		{"out of service blocks", append(beds(5)[:4], domain.Bed{Ordinal: 4, Status: domain.StatusOutOfService}), 3, 0, 0, 5},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, err := domain.PlanResize(tc.current, tc.count)
			if tc.min > 0 {
				var biu *domain.BedsInUseError
				if !errors.As(err, &biu) || biu.Min != tc.min {
					t.Fatalf("err = %v, want BedsInUseError{Min:%d}", err, tc.min)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(p.Add) != tc.add || len(p.Remove) != tc.remove {
				t.Fatalf("plan add=%d remove=%d, want %d/%d", len(p.Add), len(p.Remove), tc.add, tc.remove)
			}
		})
	}
}

func ip(n int) *int         { return &n }
func fp(f float64) *float64 { return &f }

func TestVitalValidation(t *testing.T) {
	tests := []struct {
		name  string
		in    domain.VitalInput
		empty bool
		bad   []string
	}{
		{"empty", domain.VitalInput{Note: "only a note"}, true, nil},
		{"fine", domain.VitalInput{Temp: fp(38.4), HR: ip(112), SpO2: ip(96), BPSys: ip(100), BPDia: ip(60)}, false, nil},
		{"temp low", domain.VitalInput{Temp: fp(29.9)}, false, []string{"temp"}},
		{"temp high", domain.VitalInput{Temp: fp(43.1)}, false, []string{"temp"}},
		{"spo2 over 100", domain.VitalInput{SpO2: ip(101)}, false, []string{"spo2"}},
		{"hr low", domain.VitalInput{HR: ip(19)}, false, []string{"hr"}},
		{"rr and gcs", domain.VitalInput{RR: ip(3), GCS: ip(16)}, false, []string{"rr", "gcs"}},
		{"bp needs both", domain.VitalInput{BPSys: ip(120)}, false, []string{"bp_sys"}},
		{"systolic above diastolic", domain.VitalInput{BPSys: ip(60), BPDia: ip(60)}, false, []string{"bp_sys"}},
		{"boundaries are valid", domain.VitalInput{Temp: fp(30), SpO2: ip(30), HR: ip(250), RR: ip(80), GCS: ip(3)}, false, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.in.Empty() != tc.empty {
				t.Fatalf("Empty = %v", tc.in.Empty())
			}
			got := tc.in.Validate()
			if len(got) != len(tc.bad) {
				t.Fatalf("invalid fields = %v, want %v", got, tc.bad)
			}
			for _, k := range tc.bad {
				if got[k] == "" {
					t.Errorf("%s should be invalid: %v", k, got)
				}
			}
		})
	}
	text := domain.VitalInput{Temp: fp(38.4), SpO2: ip(96), HR: ip(112), BPSys: ip(100), BPDia: ip(60)}.EventText()
	if text != "Vitals taken: temperature 38.4, oxygen 96%, pulse 112, BP 100/60." {
		t.Fatalf("event text = %q", text)
	}
}

func TestCriteria(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Jakarta")
	at := func(h int) time.Time {
		return time.Date(2026, 10, 1, 0, 0, 0, 0, loc).Add(time.Duration(h) * time.Hour)
	}
	v := func(h int, temp float64, spo2 int) domain.Vital {
		return domain.Vital{At: at(h), Temp: fp(temp), SpO2: ip(spo2)}
	}
	tests := []struct {
		name         string
		vitals       []domain.Vital
		eat          bool
		now          time.Time
		fever, o2, e bool
	}{
		{"no readings", nil, false, at(100), false, false, false},
		{"recent fever", []domain.Vital{v(0, 38.4, 96)}, false, at(47), false, true, false},
		{"fever 48 hours ago", []domain.Vital{v(0, 38.4, 96)}, true, at(48), true, true, true},
		{"later fever resets the clock", []domain.Vital{v(0, 38.4, 96), v(30, 37.8, 97)}, false, at(60), false, true, false},
		{"threshold is inclusive at 37.8", []domain.Vital{v(0, 37.8, 99)}, false, at(10), false, true, false},
		{"37.7 is not a fever, but 48 h of readings are needed", []domain.Vital{v(0, 37.7, 99), v(10, 37.0, 99)}, false, at(11), false, true, false},
		{"no fever across 48 hours of readings", []domain.Vital{v(0, 36.8, 99), v(49, 36.9, 99)}, false, at(50), true, true, false},
		{"oxygen exactly 95 is not above 95", []domain.Vital{v(0, 36.8, 95)}, false, at(1), false, false, false},
		{"latest oxygen counts", []domain.Vital{v(0, 36.8, 90), v(5, 36.8, 97)}, false, at(6), false, true, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cs := domain.Criteria(tc.vitals, tc.eat, tc.now, loc)
			if len(cs) != 3 || cs[0].ID != "fever" || cs[1].ID != "o2" || cs[2].ID != "eat" || !cs[2].Manual || cs[0].Manual {
				t.Fatalf("criteria shape = %+v", cs)
			}
			if cs[0].Met != tc.fever || cs[1].Met != tc.o2 || cs[2].Met != tc.e {
				t.Fatalf("met = %v %v %v, want %v %v %v (%+v)", cs[0].Met, cs[1].Met, cs[2].Met, tc.fever, tc.o2, tc.e, cs)
			}
		})
	}
	c := domain.Criteria([]domain.Vital{v(0, 38.4, 96)}, false, at(1), loc)
	if c[0].Note != "Last fever 38.4 at 2026-10-01 00:00." || c[1].Note != "96% at 00:00." {
		t.Fatalf("notes = %q / %q", c[0].Note, c[1].Note)
	}
}

func TestRoundInput(t *testing.T) {
	if f := (domain.RoundInput{Orders: []string{"discharge_today", "nope"}}).Validate(); f["orders"] == "" {
		t.Fatal("an unknown order code must be invalid")
	}
	if f := (domain.RoundInput{Orders: []string{"discharge_today", "repeat_cbc_tomorrow"}}).Validate(); len(f) != 0 {
		t.Fatalf("valid codes: %v", f)
	}
	full := domain.RoundInput{S: "abc", O: "abc", A: "abc", P: "abc"}
	if full.Incomplete() != "" {
		t.Fatal("complete round")
	}
	for field, in := range map[string]domain.RoundInput{
		"s": {S: "ab", O: "abc", A: "abc", P: "abc"}, "o": {S: "abc", O: "  ", A: "abc", P: "abc"},
		"a": {S: "abc", O: "abc", A: "", P: "abc"}, "p": {S: "abc", O: "abc", A: "abc", P: "a b"[:1]},
	} {
		if got := in.Incomplete(); got != field {
			t.Errorf("Incomplete = %q, want %q", got, field)
		}
	}
}

func TestChecklistAndBlockers(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Jakarta")
	at := time.Date(2026, 10, 25, 3, 0, 0, 0, time.UTC) // 10:00 WIB
	stamp := &domain.Stamp{At: at, By: "dr. Rina"}
	tests := []struct {
		name     string
		file     domain.DischargeFile
		settled  bool
		blockers []string
	}{
		{"empty file lists every required item in order", domain.DischargeFile{}, false, []string{
			"Doctor signed the discharge", "Medicines for home prepared", "Nurse explained the medicines", "Bill settled", "Belongings and wristband returned"}},
		{"signed only", domain.DischargeFile{Signed: stamp}, true, []string{"Medicines for home prepared", "Nurse explained the medicines", "Belongings and wristband returned"}},
		{"bill open blocks even when everything else is done", domain.DischargeFile{Signed: stamp, MedsPrepared: stamp, Explained: stamp, Belongings: stamp}, false, []string{"Bill settled"}},
		{"the control visit is optional", domain.DischargeFile{Signed: stamp, MedsPrepared: stamp, Explained: stamp, Belongings: stamp}, true, []string{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			items := domain.Checklist(tc.file, tc.settled, loc)
			if len(items) != 6 {
				t.Fatalf("items = %d", len(items))
			}
			got := domain.Blockers(items)
			if len(got) != len(tc.blockers) {
				t.Fatalf("blockers = %v, want %v", got, tc.blockers)
			}
			for i := range got {
				if got[i] != tc.blockers[i] {
					t.Fatalf("blockers = %v, want %v", got, tc.blockers)
				}
			}
		})
	}
	items := domain.Checklist(domain.DischargeFile{Signed: stamp, FollowUp: &domain.FollowUp{At: time.Date(2026, 10, 28, 2, 0, 0, 0, time.UTC)}}, false, loc)
	if items[0].Note != "10:00 · dr. Rina." || !items[3].Done || items[3].Note != "2026-10-28 09:00" || items[3].Required {
		t.Fatalf("notes = %+v", items)
	}
}

func TestLeaveNote(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Jakarta")
	f := domain.DischargeFile{Condition: "Afebrile, eating well, platelets 140,000"}
	if got := domain.LeaveNote(f, loc); got != "Afebrile, eating well, platelets 140,000." {
		t.Fatalf("note = %q", got)
	}
	f.Condition += "."
	f.FollowUp = &domain.FollowUp{At: time.Date(2026, 10, 28, 2, 0, 0, 0, time.UTC)}
	if got := domain.LeaveNote(f, loc); got != "Afebrile, eating well, platelets 140,000. Control visit 2026-10-28 09:00." {
		t.Fatalf("note = %q", got)
	}
}

func TestSummaryField(t *testing.T) {
	f := domain.DischargeFile{Diagnosis: "Dengue", Condition: "Well", Done: "IV fluids", Advice: "Rest"}
	if f.SummaryField() != "" {
		t.Fatal("complete")
	}
	f.Done = "ok"
	if f.SummaryField() != "done" {
		t.Fatalf("field = %q", f.SummaryField())
	}
	f.Diagnosis = "  "
	if f.SummaryField() != "diagnosis" {
		t.Fatal("diagnosis comes first")
	}
}

func TestBillSettled(t *testing.T) {
	if !(domain.BillInfo{Status: "paid", Payable: 5}).Settled() || !(domain.BillInfo{Status: "open", Payable: 0}).Settled() || (domain.BillInfo{Status: "open", Payable: 1}).Settled() {
		t.Fatal("settled rules")
	}
}
