package domain_test

import (
	"reflect"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/records/domain"
)

func f(x float64) *float64 { return &x }

func TestValidateVitals(t *testing.T) {
	tests := []struct {
		name string
		in   domain.VitalsInput
		want map[string]string // nil: valid
	}{
		{"weight only", domain.VitalsInput{WeightKg: f(11.8)}, nil},
		{"full set", domain.VitalsInput{WeightKg: f(11.8), HeightCm: f(86), TempC: f(36.8), HRBpm: f(112), SpO2Pct: f(98), BPSys: f(98), BPDia: f(62)}, nil},
		{"weight missing", domain.VitalsInput{}, map[string]string{"weight_kg": "Weight is needed to work out doses."}},
		{"weight too low", domain.VitalsInput{WeightKg: f(0.9)}, map[string]string{"weight_kg": "Weight should be 1 to 250 kg."}},
		{"weight too high", domain.VitalsInput{WeightKg: f(250.1)}, map[string]string{"weight_kg": "Weight should be 1 to 250 kg."}},
		{"weight at bounds", domain.VitalsInput{WeightKg: f(1), HeightCm: f(30), TempC: f(33)}, nil},
		{"upper bounds", domain.VitalsInput{WeightKg: f(250), HeightCm: f(230), TempC: f(43), HRBpm: f(220), SpO2Pct: f(100), BPSys: f(260), BPDia: f(160)}, nil},
		{"height out", domain.VitalsInput{WeightKg: f(10), HeightCm: f(29)}, map[string]string{"height_cm": "Height should be 30 to 230 cm."}},
		{"temp out", domain.VitalsInput{WeightKg: f(10), TempC: f(43.1)}, map[string]string{"temp_c": "Temperature should be 33 to 43 C."}},
		{"hr out", domain.VitalsInput{WeightKg: f(10), HRBpm: f(29)}, map[string]string{"hr_bpm": "Heart rate should be 30 to 220 bpm."}},
		{"hr fractional", domain.VitalsInput{WeightKg: f(10), HRBpm: f(80.5)}, map[string]string{"hr_bpm": "hr_bpm must be a whole number."}},
		{"spo2 out", domain.VitalsInput{WeightKg: f(10), SpO2Pct: f(101)}, map[string]string{"spo2_pct": "SpO2 should be 50 to 100 %."}},
		{"bp sys out", domain.VitalsInput{WeightKg: f(10), BPSys: f(59), BPDia: f(40)}, map[string]string{"bp_sys": "Systolic should be 60 to 260."}},
		{"bp dia out", domain.VitalsInput{WeightKg: f(10), BPSys: f(120), BPDia: f(29)}, map[string]string{"bp_dia": "Diastolic should be 30 to 160."}},
		{"bp needs both (sys only)", domain.VitalsInput{WeightKg: f(10), BPSys: f(120)}, map[string]string{"bp_dia": "Enter both blood pressure values or neither."}},
		{"bp needs both (dia only)", domain.VitalsInput{WeightKg: f(10), BPDia: f(80)}, map[string]string{"bp_sys": "Enter both blood pressure values or neither."}},
		{"sys must exceed dia", domain.VitalsInput{WeightKg: f(10), BPSys: f(80), BPDia: f(80)}, map[string]string{"bp_sys": "Systolic must be higher than diastolic."}},
		{"several errors", domain.VitalsInput{WeightKg: f(0), BPSys: f(70), BPDia: f(90)}, map[string]string{"weight_kg": "Weight should be 1 to 250 kg.", "bp_sys": "Systolic must be higher than diastolic."}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, got := domain.ValidateVitals(tc.in)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestValidateVitalsRoundsToStoredPrecision(t *testing.T) {
	v, fields := domain.ValidateVitals(domain.VitalsInput{WeightKg: f(11.84), HeightCm: f(86.06), TempC: f(36.85)})
	if fields != nil {
		t.Fatal(fields)
	}
	if v.WeightKg != 11.8 || *v.HeightCm != 86.1 || *v.TempC != 36.9 {
		t.Fatalf("rounded: %v %v %v", v.WeightKg, *v.HeightCm, *v.TempC)
	}
}

func TestFlagsFor(t *testing.T) {
	i := func(x int) *int { return &x }
	tests := []struct {
		name string
		v    domain.Vitals
		want domain.Flags
	}{
		{"normal", domain.Vitals{BPSys: i(98), BPDia: i(62), TempC: f(36.8), SpO2Pct: i(98)}, domain.Flags{}},
		{"nothing measured", domain.Vitals{}, domain.Flags{}},
		{"bp high by systolic", domain.Vitals{BPSys: i(140), BPDia: i(70)}, domain.Flags{BP: "high"}},
		{"bp high by diastolic", domain.Vitals{BPSys: i(120), BPDia: i(90)}, domain.Flags{BP: "high"}},
		{"bp watch by systolic", domain.Vitals{BPSys: i(130), BPDia: i(70)}, domain.Flags{BP: "watch"}},
		{"bp watch by diastolic", domain.Vitals{BPSys: i(125), BPDia: i(80)}, domain.Flags{BP: "watch"}},
		{"bp just under watch", domain.Vitals{BPSys: i(129), BPDia: i(79)}, domain.Flags{}},
		{"temp watch", domain.Vitals{TempC: f(37.5)}, domain.Flags{Temp: "watch"}},
		{"temp high", domain.Vitals{TempC: f(38)}, domain.Flags{Temp: "high"}},
		{"temp just under watch", domain.Vitals{TempC: f(37.4)}, domain.Flags{}},
		{"spo2 watch", domain.Vitals{SpO2Pct: i(94)}, domain.Flags{SpO2: "watch"}},
		{"spo2 low", domain.Vitals{SpO2Pct: i(91)}, domain.Flags{SpO2: "low"}},
		{"spo2 at 95 is fine", domain.Vitals{SpO2Pct: i(95)}, domain.Flags{}},
		{"spo2 at 92 is watch", domain.Vitals{SpO2Pct: i(92)}, domain.Flags{SpO2: "watch"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := domain.FlagsFor(tc.v); got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestNormalizeAndValidateCode(t *testing.T) {
	tests := []struct {
		in, want string
		valid    bool
	}{
		{"J06.9", "J06.9", true},
		{" j06.9 ", "J06.9", true},
		{"j069", "J06.9", true},
		{"J06", "J06", true},
		{"i10", "I10", true},
		{"J 06.9", "J06.9", true},
		{"", "", false},
		{"06.9", "06.9", false},
		{"JJ6.9", "JJ6.9", false},
		{"J06.99999", "J06.99999", false},
		{"A", "A", false},
		{"J06.", "J06.", false},
	}
	for _, tc := range tests {
		got := domain.NormalizeCode(tc.in)
		if got != tc.want || domain.ValidCode(got) != tc.valid {
			t.Errorf("%q: got %q valid=%v, want %q valid=%v", tc.in, got, domain.ValidCode(got), tc.want, tc.valid)
		}
	}
}

// The ranking tests port searchIcd10 of the web app (features/records/domain/icd10.ts).
var catalog = []domain.Icd10{
	{Code: "J06.9", Name: "Acute upper respiratory infection, unspecified", NameID: "Infeksi saluran napas atas akut", Group: "Respiratory"},
	{Code: "J06.0", Name: "Acute laryngopharyngitis", NameID: "Laringofaringitis akut", Group: "Respiratory"},
	{Code: "J00", Name: "Acute nasopharyngitis (common cold)", NameID: "Nasofaringitis akut (pilek)", Group: "Respiratory"},
	{Code: "A09", Name: "Acute diarrhea, infectious", NameID: "Diare akut", Group: "Infectious"},
	{Code: "I10", Name: "Essential hypertension", NameID: "Hipertensi esensial", Group: "Circulatory"},
	{Code: "I11.9", Name: "Hypertensive heart disease", NameID: "Penyakit jantung hipertensif", Group: "Circulatory"},
	{Code: "R05", Name: "Cough", NameID: "Batuk", Group: "Symptoms"},
	{Code: "R50.9", Name: "Fever, unspecified", NameID: "Demam", Group: "Symptoms"},
	{Code: "K30", Name: "Dyspepsia", NameID: "Dispepsia", Group: "Digestive"},
}

func codes(es []domain.Icd10) []string {
	out := make([]string, len(es))
	for i, e := range es {
		out[i] = e.Code
	}
	return out
}

func TestRankIcd10(t *testing.T) {
	tests := []struct {
		name, q, lang string
		limit         int
		want          []string
	}{
		{"exact code beats everything", "J06.9", "en", 8, []string{"J06.9"}},
		{"dots and spaces ignored", "j 069", "en", 8, []string{"J06.9"}},
		{"code without dot", "j069", "en", 8, []string{"J06.9"}},
		{"code prefix, ties by code", "j06", "en", 8, []string{"J06.0", "J06.9"}},
		{"code prefix before name prefix", "i1", "en", 8, []string{"I10", "I11.9"}},
		{"name prefix", "acute", "en", 8, []string{"A09", "J00", "J06.0", "J06.9"}},
		{"every word contained", "upper infection", "en", 8, []string{"J06.9"}},
		{"words in any order", "infection upper", "en", 8, []string{"J06.9"}},
		{"a missing word excludes", "upper pneumonia", "en", 8, nil},
		{"contained word", "pressure", "en", 8, nil},
		{"name prefix before contained word", "hypertens", "en", 8, []string{"I11.9", "I10"}}, // I10 only contains it
		{"case insensitive", "COUGH", "en", 8, []string{"R05"}},
		{"limit", "acute", "en", 2, []string{"A09", "J00"}},
		{"indonesian name", "demam", "id", 8, []string{"R50.9"}},
		{"indonesian does not match english name", "fever", "id", 8, nil},
		{"english does not match indonesian name", "batuk", "en", 8, nil},
		{"blank matches nothing", "   ", "en", 8, nil},
		{"only dots and spaces matches nothing", "..", "en", 8, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := codes(domain.RankIcd10(catalog, tc.q, tc.lang, tc.limit))
			if len(got) == 0 && len(tc.want) == 0 {
				return
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}
