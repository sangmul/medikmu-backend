package domain_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/records/domain"
)

// The examples of issue #19, one valid document per kind.
var specialtyValid = map[string]string{
	domain.KindLesionMap: `{"lesions":[{"n":1,"site":"Forehead","type":"Papules, comedones","count":14,"severity":"moderate"}],"iga_score":3,"total_count":40,
		"photo_file_ids":["9d8c7b6a-5e4f-4a3b-8c2d-1e0f9a8b7c6d"]}`,
	domain.KindEyeExam:      `{"od":{"va_without":"6/24","va_with":"6/9","pinhole":"6/7.5","iop_mmhg":26,"cup_disc":0.7},"os":{"va_without":"6/18","iop_mmhg":24.5,"cup_disc":0.6}}`,
	domain.KindTestsOrdered: `{"items":[{"title":"Visual field (HVF 24-2)","sub":"Both eyes","status":"ordered"}]}`,
	domain.KindMentalStatus: `{"areas":[{"area":"Appearance","finding":"Neat, appropriate"}],"phq9":12,"gad7":10}`,
	domain.KindSafetyPlan:   `{"risk_level":"low","updated_on":"2026-12-02","emergency_contacts":[{"name":"Ibu Retno","phone":"+6281233001122"}],"crisis_line":"119 ext. 8"}`,
	domain.KindRiskScores:   `{"heart_risk_10y_pct":24,"echo_ef_pct":48,"echo_on":"2026-03-12"}`,
	domain.KindCarePlan:     `{"items":[{"title":"Eye exam","last_done_on":"2026-02-11","status":"due"},{"title":"Foot exam","status":"do_today"}]}`,
	domain.KindTreatmentPlan: `{"items":[{"tooth":"24","treatment":"Composite filling","visit_label":"Today","cost_idr":350000},
		{"tooth":"All","treatment":"Scaling and polish","visit_label":"Next visit","cost_idr":450000}]}`,
}

func TestValidateSpecialtyValid(t *testing.T) {
	if len(specialtyValid) != len(domain.SpecialtyKinds()) {
		t.Fatalf("a fixture per kind is needed: %v", domain.SpecialtyKinds())
	}
	for kind, doc := range specialtyValid {
		t.Run(kind, func(t *testing.T) {
			data, fields := domain.ValidateSpecialty(kind, json.RawMessage(doc))
			if fields != nil {
				t.Fatalf("valid document refused: %v", fields)
			}
			if strings.ContainsAny(string(data), "\n\t") || !json.Valid(data) {
				t.Errorf("not compacted: %s", data)
			}
		})
	}
}

func TestValidateSpecialtyInvalid(t *testing.T) {
	tests := []struct {
		name  string
		kind  string
		data  string
		field string
	}{
		{"unknown kind", "nope", `{}`, "kind"},
		{"empty kind", "", `{}`, "kind"},
		{"data is not an object", domain.KindRiskScores, `[1]`, "data"},
		{"data is null", domain.KindRiskScores, `null`, "data"},
		{"trailing data", domain.KindRiskScores, `{"echo_ef_pct":48} {}`, "data"},
		{"unknown field", domain.KindRiskScores, `{"echo_ef_pct":48,"x":1}`, "data.x"},
		{"unknown nested field", domain.KindTestsOrdered, `{"items":[{"title":"a","status":"ordered","x":1}]}`, "data.items[0].x"},
		{"too large", domain.KindMentalStatus, `{"areas":[{"area":"a","finding":"` + strings.Repeat("x", 40_000) + `"}]}`, "data"},

		{"lesion: wrong severity", domain.KindLesionMap, `{"lesions":[{"n":1,"site":"a","type":"b","count":1,"severity":"bad"}]}`, "data.lesions[0].severity"},
		{"lesion: missing severity", domain.KindLesionMap, `{"lesions":[{"n":1,"site":"a","type":"b","count":1}]}`, "data.lesions[0].severity"},
		{"lesion: missing lesions", domain.KindLesionMap, `{"iga_score":2}`, "data.lesions"},
		{"lesion: empty lesions", domain.KindLesionMap, `{"lesions":[]}`, "data.lesions"},
		{"lesion: iga out of range", domain.KindLesionMap, `{"lesions":[{"n":1,"site":"a","type":"b","count":1,"severity":"mild"}],"iga_score":5}`, "data.iga_score"},
		{"lesion: fractional count", domain.KindLesionMap, `{"lesions":[{"n":1,"site":"a","type":"b","count":1.5,"severity":"mild"}]}`, "data.lesions[0].count"},
		{"lesion: count as text", domain.KindLesionMap, `{"lesions":[{"n":1,"site":"a","type":"b","count":"3","severity":"mild"}]}`, "data.lesions[0].count"},
		{"lesion: photo id not a uuid", domain.KindLesionMap, `{"lesions":[{"n":1,"site":"a","type":"b","count":1,"severity":"mild"}],"photo_file_ids":["x"]}`, "data.photo_file_ids[0]"},
		{"lesion: blank site", domain.KindLesionMap, `{"lesions":[{"n":1,"site":" ","type":"b","count":1,"severity":"mild"}]}`, "data.lesions[0].site"},

		{"eye: no eye", domain.KindEyeExam, `{}`, "data"},
		{"eye: iop too high", domain.KindEyeExam, `{"od":{"iop_mmhg":120}}`, "data.od.iop_mmhg"},
		{"eye: cup disc above 1", domain.KindEyeExam, `{"os":{"cup_disc":1.2}}`, "data.os.cup_disc"},
		{"eye: od not an object", domain.KindEyeExam, `{"od":"x"}`, "data.od"},

		{"tests: missing status", domain.KindTestsOrdered, `{"items":[{"title":"a"}]}`, "data.items[0].status"},
		{"tests: wrong status", domain.KindTestsOrdered, `{"items":[{"title":"a","status":"later"}]}`, "data.items[0].status"},
		{"tests: missing title", domain.KindTestsOrdered, `{"items":[{"status":"ordered"}]}`, "data.items[0].title"},

		{"mental: phq9 too high", domain.KindMentalStatus, `{"areas":[{"area":"a","finding":"b"}],"phq9":28}`, "data.phq9"},
		{"mental: gad7 too high", domain.KindMentalStatus, `{"areas":[{"area":"a","finding":"b"}],"gad7":22}`, "data.gad7"},
		{"mental: missing finding", domain.KindMentalStatus, `{"areas":[{"area":"a"}]}`, "data.areas[0].finding"},

		{"safety: missing risk level", domain.KindSafetyPlan, `{"crisis_line":"119"}`, "data.risk_level"},
		{"safety: wrong risk level", domain.KindSafetyPlan, `{"risk_level":"extreme"}`, "data.risk_level"},
		{"safety: bad date", domain.KindSafetyPlan, `{"risk_level":"low","updated_on":"2026-13-40"}`, "data.updated_on"},
		{"safety: bad phone", domain.KindSafetyPlan, `{"risk_level":"low","emergency_contacts":[{"name":"x","phone":"call me"}]}`, "data.emergency_contacts[0].phone"},

		{"risk: empty", domain.KindRiskScores, `{}`, "data"},
		{"risk: pct above 100", domain.KindRiskScores, `{"heart_risk_10y_pct":101}`, "data.heart_risk_10y_pct"},
		{"risk: bad date", domain.KindRiskScores, `{"echo_on":"12 Mar 2026"}`, "data.echo_on"},

		{"care: wrong status", domain.KindCarePlan, `{"items":[{"title":"a","status":"done"}]}`, "data.items[0].status"},
		{"care: missing status", domain.KindCarePlan, `{"items":[{"title":"a"}]}`, "data.items[0].status"},
		{"care: bad last_done_on", domain.KindCarePlan, `{"items":[{"title":"a","status":"ok","last_done_on":"yesterday"}]}`, "data.items[0].last_done_on"},

		{"treatment: missing cost", domain.KindTreatmentPlan, `{"items":[{"tooth":"24","treatment":"x","visit_label":"Today"}]}`, "data.items[0].cost_idr"},
		{"treatment: negative cost", domain.KindTreatmentPlan, `{"items":[{"tooth":"24","treatment":"x","visit_label":"Today","cost_idr":-1}]}`, "data.items[0].cost_idr"},
		{"treatment: fractional cost", domain.KindTreatmentPlan, `{"items":[{"tooth":"24","treatment":"x","visit_label":"Today","cost_idr":1000.5}]}`, "data.items[0].cost_idr"},
		{"treatment: too many items", domain.KindTreatmentPlan, `{"items":[` + strings.TrimSuffix(strings.Repeat(`{"tooth":"1","treatment":"x","visit_label":"Today","cost_idr":1},`, 51), ",") + `]}`, "data.items"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			data, fields := domain.ValidateSpecialty(tc.kind, json.RawMessage(tc.data))
			if data != nil || fields[tc.field] == "" {
				t.Fatalf("want an error on %q, got data=%s fields=%v", tc.field, data, fields)
			}
		})
	}
	t.Run("missing data", func(t *testing.T) {
		if _, fields := domain.ValidateSpecialty(domain.KindCarePlan, nil); fields["data"] == "" {
			t.Fatalf("%v", fields)
		}
	})
}

func TestValidateEcg(t *testing.T) {
	now := time.Date(2026, 12, 2, 3, 0, 0, 0, time.UTC)
	f := func(x float64) *float64 { return &x }
	valid := func() domain.EcgInput {
		return domain.EcgInput{RateBpm: f(88), PRMs: f(168), QRSMs: f(96), QTcMs: f(438), Rhythm: "Sinus", InvertedTLeads: []string{"V4", "V5", "V6"}, Interpretation: " Sinus rhythm. "}
	}
	e, fields := domain.ValidateEcg(valid(), now)
	if fields != nil || e.RateBpm != 88 || e.Interpretation != "Sinus rhythm." || !e.RecordedAt.Equal(now) || len(e.InvertedTLeads) != 3 {
		t.Fatalf("valid: %+v %v", e, fields)
	}

	tests := []struct {
		name   string
		mutate func(*domain.EcgInput)
		field  string
	}{
		{"rate below 20", func(i *domain.EcgInput) { i.RateBpm = f(19) }, "rate_bpm"},
		{"rate above 300", func(i *domain.EcgInput) { i.RateBpm = f(301) }, "rate_bpm"},
		{"rate missing", func(i *domain.EcgInput) { i.RateBpm = nil }, "rate_bpm"},
		{"rate fractional", func(i *domain.EcgInput) { i.RateBpm = f(88.5) }, "rate_bpm"},
		{"pr below 50", func(i *domain.EcgInput) { i.PRMs = f(49) }, "pr_ms"},
		{"pr above 400", func(i *domain.EcgInput) { i.PRMs = f(401) }, "pr_ms"},
		{"qrs below 40", func(i *domain.EcgInput) { i.QRSMs = f(39) }, "qrs_ms"},
		{"qrs above 250", func(i *domain.EcgInput) { i.QRSMs = f(251) }, "qrs_ms"},
		{"qtc below 250", func(i *domain.EcgInput) { i.QTcMs = f(249) }, "qtc_ms"},
		{"qtc above 700", func(i *domain.EcgInput) { i.QTcMs = f(701) }, "qtc_ms"},
		{"rhythm blank", func(i *domain.EcgInput) { i.Rhythm = "  " }, "rhythm"},
		{"rhythm too long", func(i *domain.EcgInput) { i.Rhythm = strings.Repeat("x", 41) }, "rhythm"},
		{"interpretation too long", func(i *domain.EcgInput) { i.Interpretation = strings.Repeat("x", 2001) }, "interpretation"},
		{"unknown lead", func(i *domain.EcgInput) { i.InvertedTLeads = []string{"V4", "V7"} }, "inverted_t_leads[1]"},
		{"duplicate lead", func(i *domain.EcgInput) { i.InvertedTLeads = []string{"V4", "V4"} }, "inverted_t_leads[1]"},
		{"lead is case sensitive", func(i *domain.EcgInput) { i.InvertedTLeads = []string{"avr"} }, "inverted_t_leads[0]"},
		{"future recording", func(i *domain.EcgInput) { at := now.Add(time.Hour); i.RecordedAt = &at }, "recorded_at"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in := valid()
			tc.mutate(&in)
			if _, fields := domain.ValidateEcg(in, now); fields[tc.field] == "" {
				t.Fatalf("want an error on %q, got %v", tc.field, fields)
			}
		})
	}
	for name, in := range map[string]domain.EcgInput{
		"lower bounds": {RateBpm: f(20), PRMs: f(50), QRSMs: f(40), QTcMs: f(250), Rhythm: "x"},
		"upper bounds": {RateBpm: f(300), PRMs: f(400), QRSMs: f(250), QTcMs: f(700), Rhythm: strings.Repeat("x", 40), InvertedTLeads: domain.EcgLeads},
	} {
		if _, fields := domain.ValidateEcg(in, now); fields != nil {
			t.Errorf("%s refused: %v", name, fields)
		}
	}
	at := now.Add(time.Minute)
	in := valid()
	in.RecordedAt = &at
	if _, fields := domain.ValidateEcg(in, now); fields != nil {
		t.Errorf("clock skew within %v refused: %v", domain.MaxEcgFutureSkew, fields)
	}
}

func TestTrendRoles(t *testing.T) {
	for _, tc := range []struct {
		role, metric string
		want         bool
	}{
		{"doctor", "bp", true}, {"doctor", "lab:hba1c", true}, {"doctor", "iop", true},
		{"nurse", "bp", true}, {"nurse", "spo2", true}, {"nurse", "lab:hba1c", false}, {"nurse", "iop", false},
		{"admin", "bp", false}, {"staff", "weight", false},
	} {
		if got := domain.CanReadTrendMetric(tc.role, tc.metric); got != tc.want {
			t.Errorf("%s %s: %v", tc.role, tc.metric, got)
		}
	}
	for m, ok := range map[string]bool{"lab:hba1c": true, "lab:": false, "lab:HbA1c": false, "lab:a b": false, "hba1c": false} {
		if _, got := domain.LabCode(m); got != ok {
			t.Errorf("LabCode(%q) = %v", m, got)
		}
	}
}
