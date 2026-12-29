package service

import "testing"

func TestNormalizeCode(t *testing.T) {
	for _, c := range []struct {
		in, want string
		ok       bool
	}{
		{"K7QX-4M2R", "K7QX-4M2R", true},
		{"k7qx4m2r", "K7QX-4M2R", true},
		{" k7qx 4m2r ", "K7QX-4M2R", true},
		{"K7QX-4M2O", "K7QX-4M20", true},
		{"K7QX-4MIL", "K7QX-4M11", true},
		{"K7QX-4M2", "", false},
		{"K7QX-4M2RR", "", false},
		{"K7QU-4M2R", "", false}, // U is not in the alphabet
		{"", "", false},
	} {
		got, ok := NormalizeCode(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("NormalizeCode(%q) = %q, %v; want %q, %v", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestMaskName(t *testing.T) {
	for in, want := range map[string]string{"Rendra Wijaya": "R***** W*****", "Ni": "N*", "Budi": "B***", "": "", "  Siti   Nur Aini ": "S*** N** A***", "Ömer": "Ö***"} {
		if got := MaskName(in); got != want {
			t.Errorf("MaskName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTerbilangAndDates(t *testing.T) {
	if got := Terbilang(30); got != "tiga puluh" {
		t.Errorf("30: %q", got)
	}
	if got := DateID("2026-11-29"); got != "29 November 2026" {
		t.Errorf("date: %q", got)
	}
	if got := addDays("2026-11-29", 1); got != "2026-11-30" {
		t.Errorf("addDays: %q", got)
	}
	if got := addDays("2026-12-31", 1); got != "2027-01-01" {
		t.Errorf("addDays across a year: %q", got)
	}
}
