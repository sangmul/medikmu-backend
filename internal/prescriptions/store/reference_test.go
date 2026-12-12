package store_test

import (
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/prescriptions/domain"
	"github.com/sangmul/medikmu-backend/internal/prescriptions/service"
)

func TestReferenceSeeds(t *testing.T) {
	f := newFixture(t, 4)
	ctx := t.Context()

	meds, err := f.st.Medicines(ctx, []string{"AMOXICILLIN_SYR_125", "CETIRIZINE_TAB_10", "NOPE"})
	if err != nil || len(meds) != 2 {
		t.Fatalf("medicines: %+v %v", meds, err)
	}
	if m := meds[0]; m.Code != "AMOXICILLIN_SYR_125" || !m.Penicillin || m.MinAgeYears != nil || m.DefaultDosesPerDay == nil || *m.DefaultDosesPerDay != 3 || m.Strength != "125 mg / 5 mL" {
		t.Errorf("amoxicillin: %+v", m)
	}
	if m := meds[1]; m.MinAgeYears == nil || *m.MinAgeYears != 6 || m.ActiveIngredient != "cetirizine" {
		t.Errorf("cetirizine tablet: %+v", m)
	}
	if none, err := f.st.Medicines(ctx, nil); err != nil || len(none) != 0 {
		t.Errorf("no codes: %v %v", none, err)
	}

	all, err := f.st.Formulary(ctx, domain.FormularyQuery{Limit: 50})
	if err != nil || len(all) != 9 || all[0].Name != "Ambroxol syrup" {
		t.Fatalf("formulary: %d %v", len(all), err)
	}
	if got, _ := f.st.Formulary(ctx, domain.FormularyQuery{Q: "CETIRIZ", Limit: 50}); len(got) != 2 {
		t.Errorf("q: %d", len(got))
	}
	if got, _ := f.st.Formulary(ctx, domain.FormularyQuery{Group: "diarrhea", Limit: 50}); len(got) != 2 {
		t.Errorf("group: %d", len(got))
	}
	if got, _ := f.st.Formulary(ctx, domain.FormularyQuery{Limit: 3}); len(got) != 3 {
		t.Errorf("limit: %d", len(got))
	}
	// LIKE wildcards in the query are literal.
	for _, q := range []string{"%", "_", `\`} {
		if got, err := f.st.Formulary(ctx, domain.FormularyQuery{Q: q, Limit: 50}); err != nil || len(got) != 0 {
			t.Errorf("q=%q matched %d (%v)", q, len(got), err)
		}
	}

	forms, err := f.st.CompoundForms(ctx)
	if err != nil || len(forms) != 4 || forms[0].Code != "powder_packets" || !forms[0].Counted || !forms[3].Topical || forms[3].Defaults.Quantity != "15 g" {
		t.Errorf("forms: %+v %v", forms, err)
	}
	agents, err := f.st.CompoundAgents(ctx)
	if err != nil || len(agents) != 9 {
		t.Fatalf("agents: %d %v", len(agents), err)
	}
	by := map[string]domain.CompoundAgent{}
	for _, a := range agents {
		by[a.Code] = a
	}
	if a := by["PARACETAMOL"]; a.MaxMgPerKgDay == nil || *a.MaxMgPerKgDay != 60 || a.TypicalAmount != "120" || a.Penicillin {
		t.Errorf("paracetamol: %+v", a)
	}
	if a := by["AMBROXOL"]; a.MaxMgPerKgDay == nil || *a.MaxMgPerKgDay != 1.6 || a.MinAgeYears == nil || *a.MinAgeYears != 2 {
		t.Errorf("ambroxol: %+v", a)
	}
	if a := by["HYDROCORTISONE"]; !a.Topical || a.MaxMgPerKgDay != nil || by["AMOXICILLIN"].Penicillin != true {
		t.Errorf("hydrocortisone / amoxicillin: %+v", a)
	}
}

func TestTemplatesAreScopedToTheirOwner(t *testing.T) {
	f := newFixture(t, 4)
	ctx := t.Context()
	if _, err := f.pool.Exec(ctx, `INSERT INTO prescription_templates (id, scope, facility_id, owner_user_id, name, medicine_codes)
		VALUES ('doctor:1', 'doctor', $1, $2, 'My cough', ARRAY['AMBROXOL_SYR_15'])`, f.facA, f.doc); err != nil {
		t.Fatal(err)
	}
	if got, err := f.st.Templates(ctx, f.facA, f.doc); err != nil || len(got) != 5 || got[0].Scope != "global" || got[4].ID != "doctor:1" || got[4].MedicineCodes[0] != "AMBROXOL_SYR_15" {
		t.Errorf("owner: %+v %v", got, err)
	}
	if got, _ := f.st.Templates(ctx, f.facA, f.doc2); len(got) != 4 {
		t.Errorf("another doctor of the facility: %d", len(got))
	}
	if got, _ := f.st.Templates(ctx, f.facB, f.doc); len(got) != 4 {
		t.Errorf("the owner in another facility: %d", len(got))
	}
	for _, g := range mustTemplates(t, f) {
		if g.ID == "global:blank" && (g.MedicineCodes == nil || len(g.MedicineCodes) != 0) {
			t.Errorf("blank template must have an empty list, got %v", g.MedicineCodes)
		}
	}
	// A global row cannot carry an owner, a doctor row must.
	if _, err := f.pool.Exec(ctx, `INSERT INTO prescription_templates (id, scope, owner_user_id, name) VALUES ('x', 'global', $1, 'x')`, f.doc); err == nil {
		t.Error("a global template with an owner must be refused")
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO prescription_templates (id, scope, name) VALUES ('y', 'doctor', 'y')`); err == nil {
		t.Error("a doctor template without an owner must be refused")
	}
}

func mustTemplates(t *testing.T, f *fixture) []domain.Template {
	t.Helper()
	got, err := f.st.Templates(t.Context(), f.facA, f.doc)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestFrequentCountsOnlyTheDoctorsSignedLines(t *testing.T) {
	f := newFixture(t, 4)
	ctx := t.Context()
	now := time.Now().UTC()
	sign := func(p domain.Prescription, when time.Time) string {
		return f.sign(t, p, when)
	}

	// Two signed prescriptions of doc (paracetamol + a compound each), one 40 days old, one void, one draft.
	recent := f.draft(t, f.doc, now.Add(-2*time.Hour))
	sign(recent, now.Add(-time.Hour))
	old := f.draft(t, f.doc, now.Add(-41*24*time.Hour))
	sign(old, now.Add(-40*24*time.Hour))
	voided := f.draft(t, f.doc, now.Add(-3*time.Hour))
	sign(voided, now.Add(-2*time.Hour))
	if err := f.st.Void(ctx, f.facA, voided.ID, domain.VoidInput{ActorID: f.doc, Reason: "typo", At: now}); err != nil {
		t.Fatal(err)
	}
	f.draft(t, f.doc, now)

	got, err := f.st.Frequent(ctx, f.facA, f.doc, "month", 4)
	if err != nil || len(got) != 1 || got[0].MedicineCode != "PARACETAMOL_SYR_120" || got[0].Count != 1 || got[0].Name != "Paracetamol syrup" {
		t.Fatalf("month: %+v %v (the void, draft, old and compound lines must not count)", got, err)
	}
	if got, _ = f.st.Frequent(ctx, f.facA, f.doc, "year", 4); len(got) != 1 || got[0].Count != 2 {
		t.Errorf("year: %+v", got)
	}
	if got, _ = f.st.Frequent(ctx, f.facA, f.doc, "week", 4); len(got) != 1 || got[0].Count != 1 {
		t.Errorf("week: %+v", got)
	}
	// Another doctor and another facility see nothing of it.
	if got, _ = f.st.Frequent(ctx, f.facA, f.doc2, "year", 4); len(got) != 0 {
		t.Errorf("another doctor: %+v", got)
	}
	if got, _ = f.st.Frequent(ctx, f.facB, f.doc, "year", 4); len(got) != 0 {
		t.Errorf("another facility: %+v", got)
	}
}

// The engine on the real seed: the same function as signing, against Postgres.
func TestSafetyOnTheSeed(t *testing.T) {
	f := newFixture(t, 4)
	engine := service.NewSafety(f.st, func() time.Time { return time.Date(2026, 12, 2, 3, 0, 0, 0, time.UTC) })
	kg := 11.8
	res, err := engine.Check(t.Context(), domain.SafetyRequest{FacilityID: f.facA,
		Patient:  domain.PatientProfile{ID: f.patA, BirthDate: "2024-07-14", Allergies: []string{"Penicillin"}},
		WeightKg: &kg,
		Items: []domain.Item{
			{ID: "1", MedicineCode: "AMOXICILLIN_SYR_125", Name: "Amoxicillin syrup", Dose: "5 mL", Frequency: "3 times a day", Duration: "5 days"},
			{ID: "2", MedicineCode: "CETIRIZINE_TAB_10", Name: "Cetirizine tablet", Dose: "1", Frequency: "Once a day", Duration: "5 days"},
			{ID: "3", Name: "Compound", Dose: "1 packet", Frequency: "3 times a day", Duration: "3 days", Compound: &domain.Compound{Form: "powder_packets",
				Ingredients: []domain.Ingredient{{AgentCode: "PARACETAMOL", Name: "Paracetamol", Amount: "750"}}}},
		}})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, i := range res.Issues {
		got[i.ItemID+":"+i.Code] = true
	}
	for _, want := range []string{"1:penicillin_allergy", "2:min_age", "3:max_dose_exceeded"} {
		if !got[want] {
			t.Errorf("missing %s in %+v", want, res.Issues)
		}
	}
}
