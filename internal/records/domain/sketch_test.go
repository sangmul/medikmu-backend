package domain_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/records/domain"
)

func TestValidFDI(t *testing.T) {
	valid := []string{"11", "18", "21", "28", "31", "38", "41", "48", "51", "55", "61", "65", "71", "75", "81", "85"}
	invalid := []string{"", "1", "10", "19", "20", "29", "30", "39", "40", "49", "50", "56", "59", "60", "66", "70", "76", "80", "86", "90", "99", "00",
		"111", "1a", "+1", "-1", " 1", "1 ", "٣١", "1.", "5", "ab"}
	for _, s := range valid {
		if !domain.ValidFDI(s) {
			t.Errorf("%q should be valid", s)
		}
	}
	for _, s := range invalid {
		if domain.ValidFDI(s) {
			t.Errorf("%q should be invalid", s)
		}
	}
	// 32 adult + 20 primary teeth
	n := 0
	for i := 0; i < 100; i++ {
		if domain.ValidFDI(fmt.Sprintf("%02d", i)) {
			n++
		}
	}
	if n != 52 {
		t.Errorf("%d valid numbers, want 52", n)
	}
}

func TestValidateTeeth(t *testing.T) {
	long := strings.Repeat("a", 201)
	for _, c := range []struct {
		name  string
		teeth map[string]domain.Tooth
		want  map[string]string
	}{
		{"empty", map[string]domain.Tooth{}, nil},
		{"fine", map[string]domain.Tooth{"18": {Condition: "missing", Note: "Extracted 2019"}, "55": {Condition: "crown"}, "24": {Condition: "healthy"}}, nil},
		{"bad number", map[string]domain.Tooth{"19": {Condition: "cavity"}}, map[string]string{"teeth.19": "not a valid FDI tooth number"}},
		{"bad condition", map[string]domain.Tooth{"24": {Condition: "rotten"}}, map[string]string{"teeth.24.condition": "unknown condition"}},
		{"empty condition", map[string]domain.Tooth{"24": {}}, map[string]string{"teeth.24.condition": "unknown condition"}},
		{"long note", map[string]domain.Tooth{"24": {Condition: "cavity", Note: long}}, map[string]string{"teeth.24.note": "must be 200 characters or less"}},
		{"note of 200 runes", map[string]domain.Tooth{"24": {Condition: "cavity", Note: strings.Repeat("é", 200)}}, nil},
		{"several", map[string]domain.Tooth{"19": {Condition: "cavity"}, "24": {Condition: "x"}},
			map[string]string{"teeth.19": "not a valid FDI tooth number", "teeth.24.condition": "unknown condition"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := domain.ValidateTeeth(c.teeth)
			if len(got) != len(c.want) {
				t.Fatalf("got %v want %v", got, c.want)
			}
			for k, v := range c.want {
				if got[k] != v {
					t.Errorf("%s: got %q want %q", k, got[k], v)
				}
			}
		})
	}
}

func TestNormalizeAndChangedTeeth(t *testing.T) {
	in := map[string]domain.Tooth{"18": {Condition: "missing"}, "24": {Condition: "healthy", Note: "ok"}}
	if got := domain.Normalize(in); len(got) != 1 || got["18"].Condition != "missing" {
		t.Errorf("normalize: %v", got)
	}
	before := map[string]domain.Tooth{"18": {Condition: "missing", Note: "x"}, "24": {Condition: "cavity"}, "26": {Condition: "cavity"}}
	after := map[string]domain.Tooth{"18": {Condition: "missing", Note: "x"}, "24": {Condition: "filling"}, "38": {Condition: "planned"}}
	if got := domain.ChangedTeeth(before, after); !slices.Equal(got, []string{"24", "26", "38"}) {
		t.Errorf("changed: %v", got)
	}
	if got := domain.ChangedTeeth(nil, nil); got == nil || len(got) != 0 {
		t.Errorf("no change must be an empty list, got %#v", got)
	}
}

func TestValidatePins(t *testing.T) {
	ok := domain.Pin{N: 1, X: 412, Y: 188, Color: "#c8451f", Title: "Papules", Note: "14"}
	with := func(f func(*domain.Pin)) []domain.Pin { p := ok; f(&p); return []domain.Pin{p} }
	many := make([]domain.Pin, 51)
	for i := range many {
		many[i] = domain.Pin{N: i%50 + 1, Color: "#000000"}
	}
	for _, c := range []struct {
		name string
		pins []domain.Pin
		want string // a failing field, "" for none
	}{
		{"none", nil, ""},
		{"fine", []domain.Pin{ok, {N: 2, X: 0, Y: 690, Color: "#1F4E80"}, {N: 3, X: 920, Y: 0, Color: "#1f4e80"}}, ""},
		{"51 pins", many, "pins"},
		{"x too big", with(func(p *domain.Pin) { p.X = 921 }), "pins.0.x"},
		{"x negative", with(func(p *domain.Pin) { p.X = -1 }), "pins.0.x"},
		{"y too big", with(func(p *domain.Pin) { p.Y = 691 }), "pins.0.y"},
		{"n zero", with(func(p *domain.Pin) { p.N = 0 }), "pins.0.n"},
		{"n too big", with(func(p *domain.Pin) { p.N = 51 }), "pins.0.n"},
		{"duplicate n", []domain.Pin{ok, ok}, "pins.1.n"},
		{"color", with(func(p *domain.Pin) { p.Color = "red" }), "pins.0.color"},
		{"color short", with(func(p *domain.Pin) { p.Color = "#fff" }), "pins.0.color"},
		{"title", with(func(p *domain.Pin) { p.Title = strings.Repeat("a", 101) }), "pins.0.title"},
		{"note", with(func(p *domain.Pin) { p.Note = strings.Repeat("a", 501) }), "pins.0.note"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := domain.ValidatePins(c.pins, 920, 690)
			if c.want == "" && len(got) != 0 || c.want != "" && got[c.want] == "" {
				t.Fatalf("got %v want field %q", got, c.want)
			}
		})
	}
	if got := domain.ValidatePins(many, 920, 690); got["pins"] != "at most 50 pins" {
		t.Errorf("message: %v", got)
	}
}

func TestSketchTemplates(t *testing.T) {
	for _, id := range []string{"face-front", "blank", "chest-xray", "teeth-adult", "lung-zones"} {
		if !domain.ValidSketchTemplate(id) {
			t.Errorf("%s should be known", id)
		}
	}
	for _, id := range []string{"", "Face-Front", "face", "../x"} {
		if domain.ValidSketchTemplate(id) {
			t.Errorf("%q should be unknown", id)
		}
	}
}
