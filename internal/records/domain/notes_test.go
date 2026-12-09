package domain_test

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/records/domain"
)

// The allow-list of the issue: every specialty accepts exactly its own keys.
func TestSectionAllowListPerSpecialty(t *testing.T) {
	want := map[string][]string{
		"pediatrics": {"s", "o", "a", "p"}, "general_practice": {"cc", "ex", "as", "pl"}, "internal_medicine": {"ih", "as", "pl"},
		"cardiology": {"pp", "as", "pl"}, "obgyn": {"co", "ex", "ap"}, "dentistry": {"co", "fi", "dp"}, "dermatology": {"hi", "sk", "dp"},
		"ophthalmology": {"co", "fi", "ap"}, "psychiatry": {"pr", "as", "pl"}, "ent": {"co", "fi", "ap"}, "neurology": {"co", "ex", "ap"},
		"orthopedics": {"co", "ex", "ap"},
	}
	all := map[string]bool{}
	for _, keys := range want {
		for _, k := range keys {
			all[k] = true
		}
	}
	for specialty, keys := range want {
		if !domain.ValidNoteSpecialty(specialty) || !slices.Equal(domain.SectionKeys(specialty), keys) {
			t.Errorf("%s: keys %v", specialty, domain.SectionKeys(specialty))
		}
		for k := range all {
			got := domain.ValidateSections(specialty, map[string]string{k: "text"})
			if slices.Contains(keys, k) != (got == nil) {
				t.Errorf("%s accepts %q: %v", specialty, k, got)
			}
			if !slices.Contains(keys, k) && got["sections."+k] != "unknown section for "+specialty {
				t.Errorf("%s/%s message: %v", specialty, k, got)
			}
		}
	}
	if domain.ValidNoteSpecialty("astrology") || domain.SectionKeys("astrology") != nil {
		t.Error("unknown specialty has a layout")
	}
	if got := domain.ValidateSections("astrology", nil); got["specialty"] == "" {
		t.Errorf("unknown specialty: %v", got)
	}
}

func TestSectionLength(t *testing.T) {
	ok := map[string]string{"s": strings.Repeat("é", 4000)}
	if got := domain.ValidateSections("pediatrics", ok); got != nil {
		t.Errorf("4000 runes: %v", got)
	}
	got := domain.ValidateSections("pediatrics", map[string]string{"s": strings.Repeat("a", 4001), "xx": "a"})
	want := map[string]string{"sections.s": "must be 4000 characters or less", "sections.xx": "unknown section for pediatrics"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v", got)
	}
}

func TestTitleOf(t *testing.T) {
	tests := []struct{ name, primary, chief, want string }{
		{"primary diagnosis wins", "Otitis media", "cough", "Otitis media"},
		{"first line of the complaint", "", "Cough for two days\nand fever", "Cough for two days"},
		{"trimmed", "", "  \n Cough\nfever", "Cough"},
		{"cut to 80 runes", "", strings.Repeat("é", 100), strings.Repeat("é", 80)},
		{"nothing", "", "", ""},
	}
	for _, tt := range tests {
		if got := domain.TitleOf(tt.primary, tt.chief); got != tt.want {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestHasContent(t *testing.T) {
	if domain.HasContent(nil) || domain.HasContent(map[string]string{"s": " \n"}) || !domain.HasContent(map[string]string{"s": "", "p": "x"}) {
		t.Error("HasContent")
	}
}

func TestCanUseNotes(t *testing.T) {
	for role, want := range map[string]bool{"doctor": true, "nurse": false, "staff": false, "admin": false, "pharmacist": false, "finance": false, "": false} {
		if domain.CanUseNotes(role) != want {
			t.Errorf("%q", role)
		}
	}
}
