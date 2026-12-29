package safety_test

import (
	"reflect"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/prescriptions/domain"
	"github.com/sangmul/medikmu-backend/internal/prescriptions/domain/safety"
)

func ip(i int) *int         { return &i }
func fp(f float64) *float64 { return &f }

var ref = safety.Reference{
	Medicines: map[string]domain.FormularyMedicine{
		"AMOXICILLIN_SYR_125": {Code: "AMOXICILLIN_SYR_125", Name: "Amoxicillin syrup", ActiveIngredient: "amoxicillin", Penicillin: true},
		"CETIRIZINE_SYR_5":    {Code: "CETIRIZINE_SYR_5", Name: "Cetirizine syrup", ActiveIngredient: "cetirizine", MinAgeYears: ip(2)},
		"CETIRIZINE_TAB_10":   {Code: "CETIRIZINE_TAB_10", Name: "Cetirizine tablet", ActiveIngredient: "cetirizine", MinAgeYears: ip(6)},
		"PARACETAMOL_SYR_120": {Code: "PARACETAMOL_SYR_120", Name: "Paracetamol syrup", ActiveIngredient: "paracetamol"},
	},
	Agents: []domain.CompoundAgent{
		{Code: "PARACETAMOL", Name: "Paracetamol", MaxMgPerKgDay: fp(60)},
		{Code: "AMBROXOL", Name: "Ambroxol", MaxMgPerKgDay: fp(1.6), MinAgeYears: ip(2)},
		{Code: "AMOXICILLIN", Name: "Amoxicillin", MaxMgPerKgDay: fp(90), Penicillin: true},
		{Code: "HYDROCORTISONE", Name: "Hydrocortisone", Topical: true},
	},
	Forms: map[string]domain.CompoundForm{
		"powder_packets":    {Code: "powder_packets", Counted: true},
		"ointment_or_cream": {Code: "ointment_or_cream", Topical: true},
	},
}

func line(id, code, name string) domain.Item {
	return domain.Item{ID: id, MedicineCode: code, Name: name, Dose: "5 mL", Frequency: "3 times a day", Duration: "5 days"}
}

func compound(id, form, freq string, per *int, ings ...domain.Ingredient) domain.Item {
	return domain.Item{ID: id, Name: "Compound", Dose: "1 packet", Frequency: freq, DosesPerDay: per, Duration: "3 days",
		Compound: &domain.Compound{Form: form, Ingredients: ings}}
}

func ing(code, name, amount string) domain.Ingredient {
	return domain.Ingredient{AgentCode: code, Name: name, Amount: amount}
}

type want struct {
	level, code, id, ingredient string
	index                       int
}

func TestCheck(t *testing.T) {
	child := safety.Patient{AgeYears: 2}
	tests := []struct {
		name   string
		in     safety.Input
		want   []want
		passed []string
	}{
		{"clean", safety.Input{Patient: child, WeightKg: fp(11.8), Items: []domain.Item{line("a", "PARACETAMOL_SYR_120", "Paracetamol syrup")}},
			nil, []string{"allergy_checked", "age_checked"}},
		{"penicillin allergy, case insensitive substring", safety.Input{Patient: safety.Patient{AgeYears: 5, Allergies: []string{"PENICILLIN G"}}, Items: []domain.Item{line("c1", "AMOXICILLIN_SYR_125", "Amoxicillin syrup")}},
			[]want{{"stop", "penicillin_allergy", "c1", "", 0}}, []string{"age_checked"}},
		{"no allergy, penicillin fine", safety.Input{Patient: safety.Patient{AgeYears: 5, Allergies: []string{"Peanuts"}}, Items: []domain.Item{line("c1", "AMOXICILLIN_SYR_125", "Amoxicillin syrup")}},
			nil, []string{"allergy_checked", "age_checked"}},
		{"min age of an item", safety.Input{Patient: safety.Patient{AgeYears: 5}, Items: []domain.Item{line("c1", "CETIRIZINE_TAB_10", "Cetirizine tablet")}},
			[]want{{"stop", "min_age", "c1", "", 0}}, []string{"allergy_checked"}},
		{"age equal to the minimum passes", safety.Input{Patient: safety.Patient{AgeYears: 6}, Items: []domain.Item{line("c1", "CETIRIZINE_TAB_10", "Cetirizine tablet")}},
			nil, []string{"allergy_checked", "age_checked"}},
		{"duplicate cetirizine", safety.Input{Patient: safety.Patient{AgeYears: 8}, Items: []domain.Item{line("a", "CETIRIZINE_SYR_5", "Cetirizine syrup"), line("b", "CETIRIZINE_TAB_10", "Cetirizine tablet")}},
			[]want{{"stop", "duplicate_therapy", "b", "", 1}}, []string{"allergy_checked", "age_checked"}},
		{"empty compound", safety.Input{Patient: child, Items: []domain.Item{compound("c", "powder_packets", "3 times a day", nil)}},
			[]want{{"stop", "compound_empty", "c", "", 0}}, []string{"allergy_checked", "age_checked"}},
		{"missing amount", safety.Input{Patient: child, WeightKg: fp(10), Items: []domain.Item{compound("c", "powder_packets", "3 times a day", nil, ing("PARACETAMOL", "Paracetamol", ""), ing("AMBROXOL", "Ambroxol", "0"))}},
			[]want{{"stop", "amount_missing", "c", "PARACETAMOL", 0}, {"stop", "amount_missing", "c", "AMBROXOL", 0}}, []string{"allergy_checked", "age_checked"}},
		{"agent min age and penicillin", safety.Input{Patient: safety.Patient{AgeYears: 1, Allergies: []string{"penicillin"}}, WeightKg: fp(10), Items: []domain.Item{compound("c", "powder_packets", "once a day", nil, ing("AMBROXOL", "Ambroxol", "1"), ing("AMOXICILLIN", "Amoxicillin", "100"))}},
			[]want{{"stop", "min_age", "c", "AMBROXOL", 0}, {"stop", "penicillin_allergy", "c", "AMOXICILLIN", 0}}, []string{"doses_in_range"}},
		{"max dose exceeded", safety.Input{Patient: child, WeightKg: fp(10), Items: []domain.Item{compound("c", "powder_packets", "3 times a day, after meals", nil, ing("PARACETAMOL", "Paracetamol", "250"))}},
			[]want{{"stop", "max_dose_exceeded", "c", "PARACETAMOL", 0}}, []string{"allergy_checked", "age_checked"}},
		{"exactly the maximum passes", safety.Input{Patient: child, WeightKg: fp(10), Items: []domain.Item{compound("c", "powder_packets", "", ip(3), ing("PARACETAMOL", "Paracetamol", "200"))}},
			nil, []string{"allergy_checked", "age_checked", "doses_in_range"}},
		{"topical compound is skipped", safety.Input{Patient: child, WeightKg: fp(2), Items: []domain.Item{compound("c", "ointment_or_cream", "Twice a day", nil, ing("HYDROCORTISONE", "Hydrocortisone", "1"))}},
			nil, []string{"allergy_checked", "age_checked"}},
		{"structured doses per day beats the text", safety.Input{Patient: child, WeightKg: fp(10), Items: []domain.Item{compound("c", "powder_packets", "When needed", ip(2), ing("PARACETAMOL", "Paracetamol", "400"))}},
			[]want{{"stop", "max_dose_exceeded", "c", "PARACETAMOL", 0}}, []string{"allergy_checked", "age_checked"}},
		{"frequency not fixed: dose cannot be checked, no claim", safety.Input{Patient: child, WeightKg: fp(10), Items: []domain.Item{compound("c", "powder_packets", "When wheezing", nil, ing("PARACETAMOL", "Paracetamol", "900"))}},
			nil, []string{"allergy_checked", "age_checked"}},
		{"agent found by name", safety.Input{Patient: child, WeightKg: fp(10), Items: []domain.Item{compound("c", "powder_packets", "3 times a day", nil, ing("", "paracetamol", "250"))}},
			[]want{{"stop", "max_dose_exceeded", "c", "PARACETAMOL", 0}}, []string{"allergy_checked", "age_checked"}},
		{"ingredient also prescribed alone", safety.Input{Patient: child, WeightKg: fp(10), Items: []domain.Item{line("a", "PARACETAMOL_SYR_120", "Paracetamol syrup"), compound("c", "powder_packets", "3 times a day", nil, ing("PARACETAMOL", "Paracetamol", "100"))}},
			[]want{{"stop", "ingredient_also_prescribed", "c", "PARACETAMOL", 1}}, []string{"allergy_checked", "age_checked", "doses_in_range"}},
		{"missing weight warns", safety.Input{Patient: child, Items: []domain.Item{compound("c", "powder_packets", "3 times a day", nil, ing("PARACETAMOL", "Paracetamol", "100"))}},
			[]want{{"warning", "weight_unknown", "", "", -1}}, []string{"allergy_checked", "age_checked"}},
		{"no weight needed without a compound", safety.Input{Patient: child, Items: []domain.Item{line("a", "PARACETAMOL_SYR_120", "Paracetamol syrup")}},
			nil, []string{"allergy_checked", "age_checked"}},
		{"unknown medicine code is not judged", safety.Input{Patient: safety.Patient{AgeYears: 1, Allergies: []string{"penicillin"}}, Items: []domain.Item{line("a", "", "Something else")}},
			nil, []string{"allergy_checked", "age_checked"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := safety.Check(tt.in, ref)
			var ws []want
			for _, i := range got.Issues {
				ws = append(ws, want{i.Level, i.Code, i.ItemID, i.Ingredient, i.ItemIndex})
				if i.Message == "" {
					t.Errorf("issue %s has no message", i.Code)
				}
			}
			if !reflect.DeepEqual(ws, tt.want) {
				t.Errorf("issues = %+v, want %+v", ws, tt.want)
			}
			if !reflect.DeepEqual(got.Passed, tt.passed) {
				t.Errorf("passed = %v, want %v", got.Passed, tt.passed)
			}
		})
	}
}

func TestMaxDoseMessage(t *testing.T) {
	got := safety.Check(safety.Input{Patient: safety.Patient{AgeYears: 2}, WeightKg: fp(11.8),
		Items: []domain.Item{compound("c", "powder_packets", "3 times a day", nil, ing("PARACETAMOL", "Paracetamol", "750"))}}, ref)
	if len(got.Issues) != 1 {
		t.Fatalf("issues = %+v", got.Issues)
	}
	// 750 x 3 / 11.8 = 190.677 -> 190.7
	if want := "Paracetamol comes to 190.7 mg/kg a day, above the usual maximum of 60 mg/kg."; got.Issues[0].Message != want {
		t.Errorf("message = %q, want %q", got.Issues[0].Message, want)
	}
}

func TestDosesPerDay(t *testing.T) {
	for in, want := range map[string]int{"Once a day, in the evening": 1, "twice daily": 2, "3 times a day": 3, "3 times a day, after meals": 3, "When wheezing": 0, "": 0, "After each loose stool": 0, "0 times": 0} {
		if got := safety.DosesPerDay(in); got != want {
			t.Errorf("DosesPerDay(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestAmount(t *testing.T) {
	for in, want := range map[string]float64{"120": 120, "2.5": 2.5, "2,5": 2.5, " 5 ": 5, "": 0, "0": 0, "-1": 0, "abc": 0, "1e3": 0, "12345678": 0} {
		if got := safety.Amount(in); got != want {
			t.Errorf("Amount(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestAnnotations(t *testing.T) {
	amox := ref.Medicines["AMOXICILLIN_SYR_125"]
	if _, _, b := safety.MedicineBlocked(amox, safety.Patient{AgeYears: 5, Allergies: []string{"penicillin"}}); !b {
		t.Error("amoxicillin must be blocked for a penicillin allergy")
	}
	if _, _, b := safety.MedicineBlocked(amox, safety.Patient{AgeYears: 5}); b {
		t.Error("amoxicillin must not be blocked without allergy")
	}
	tab := ref.Medicines["CETIRIZINE_TAB_10"]
	if code, msg, u := safety.MedicineUnsuitable(tab, safety.Patient{AgeYears: 2}); !u || code != "min_age" || msg != "Not suitable under 6 years" {
		t.Errorf("unsuitable = %q %q %v", code, msg, u)
	}
}

func TestAgeYears(t *testing.T) {
	on := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	for birth, want := range map[string]int{"2024-07-14": 2, "2024-12-12": 2, "2024-12-13": 1, "2026-12-12": 0, "2030-01-01": 0, "1990-01-01": 36, "garbage": 0} {
		if got := safety.AgeYears(birth, on); got != want {
			t.Errorf("AgeYears(%q) = %d, want %d", birth, got, want)
		}
	}
}
