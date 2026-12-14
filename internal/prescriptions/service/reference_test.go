package service_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/prescriptions/domain"
	"github.com/sangmul/medikmu-backend/internal/prescriptions/rxtest"
	"github.com/sangmul/medikmu-backend/internal/prescriptions/service"
)

// newRefEnv is an env with the real safety engine on the fake reference data. patKen is 2 years old, allergic to
// penicillin and weighs 11.8 kg.
func newRefEnv(t *testing.T) (*env, *rxtest.Reference) {
	t.Helper()
	ref := rxtest.NewReference()
	var e *env
	e = newEnv(t, service.WithReference(ref), service.WithSafety(service.NewSafety(ref, func() time.Time { return *e.clock })))
	return e, ref
}

func amoxicillin(id string) domain.Item {
	return domain.Item{ID: id, MedicineCode: "AMOXICILLIN_SYR_125", Name: "Amoxicillin syrup", Dose: "5 mL", Frequency: "3 times a day", DosesPerDay: intp(3), Duration: "5 days"}
}

func paracetamolPowder(id, amount string) domain.Item {
	return domain.Item{ID: id, Name: "Compound powder packets", Dose: "1 packet", Frequency: "3 times a day, after meals", Duration: "3 days",
		Compound: &domain.Compound{Form: "powder_packets", Ingredients: []domain.Ingredient{{AgentCode: "PARACETAMOL", Name: "Paracetamol", Amount: amount}}}}
}

func codes(issues []domain.SafetyIssue) []string {
	var out []string
	for _, i := range issues {
		out = append(out, i.Level+":"+i.Code)
	}
	return out
}

func TestCheck(t *testing.T) {
	e, _ := newRefEnv(t)
	ctx := t.Context()

	res, err := e.svc.Check(ctx, doctor, domain.CheckInput{PatientID: patKen, Items: []domain.Item{amoxicillin("c1"), paracetamolPowder("c2", "750")}})
	if err != nil {
		t.Fatal(err)
	}
	// The weight comes from the latest measurement (11.8 kg): 750 mg x 3 / 11.8 = 190.7 mg/kg a day.
	if res.OK || !slices.Equal(codes(res.Issues), []string{"stop:penicillin_allergy", "stop:max_dose_exceeded"}) {
		t.Fatalf("result: %+v", res)
	}
	if res.Issues[0].ItemID != "c1" || res.Issues[1].ItemID != "c2" || res.Issues[1].Ingredient != "PARACETAMOL" ||
		!strings.Contains(res.Issues[1].Message, "190.7 mg/kg") {
		t.Errorf("issues: %+v", res.Issues)
	}
	if !slices.Equal(res.NotChecked, []string{"interactions"}) {
		t.Errorf("not_checked = %v: the engine must say it does not check interactions", res.NotChecked)
	}
	for _, p := range res.Passed {
		if p == "interactions" || strings.Contains(p, "interaction") {
			t.Errorf("passed claims interactions: %v", res.Passed)
		}
	}
	if a := lastAudit(e); a.Action != "rx.check" || a.PatientID != patKen || a.FacilityID != facA || a.ActorID != doctor.UserID || a.ResourceID != "" {
		t.Errorf("audit: %+v", a)
	}
	if blob := fmt.Sprint(lastAudit(e).Metadata); strings.Contains(blob, "moxi") || strings.Contains(blob, "Paracetamol") || strings.Contains(blob, "c1") {
		t.Errorf("audit leaks the lines: %s", blob)
	}

	// Nothing is saved.
	if got, _ := e.svc.List(ctx, doctor, domain.ListFilter{PatientID: patKen, ViewerID: doctor.UserID}, ""); len(got.Rows) != 0 {
		t.Errorf("a check must not save anything: %+v", got)
	}

	// A clean list passes, an explicit weight wins over the measured one.
	kg := 10.0
	res, err = e.svc.Check(ctx, doctor, domain.CheckInput{PatientID: patKen, WeightKg: &kg, Items: []domain.Item{paracetamolPowder("c2", "120")}})
	if err != nil || !res.OK || len(res.Issues) != 0 || !slices.Contains(res.Passed, "allergy_checked") || !slices.Contains(res.Passed, "doses_in_range") {
		t.Fatalf("clean check: %+v %v", res, err)
	}
	kg = 1
	res, _ = e.svc.Check(ctx, doctor, domain.CheckInput{PatientID: patKen, WeightKg: &kg, Items: []domain.Item{paracetamolPowder("c2", "120")}})
	if res.OK {
		t.Errorf("120 mg x 3 on 1 kg must exceed 60 mg/kg: %+v", res)
	}
}

func TestCheckComposeInProgress(t *testing.T) {
	e, _ := newRefEnv(t)
	// An empty compound and a missing amount are findings, not request errors: the doctor is still composing.
	res, err := e.svc.Check(t.Context(), doctor, domain.CheckInput{PatientID: patKen, Items: []domain.Item{
		{ID: "a", Name: "Compound", Compound: &domain.Compound{Form: "capsules"}},
		{ID: "b", Name: "Compound", Compound: &domain.Compound{Form: "capsules", Ingredients: []domain.Ingredient{{Name: "Paracetamol", AgentCode: "PARACETAMOL", Amount: ""}}}},
	}})
	if err != nil || !slices.Equal(codes(res.Issues), []string{"stop:compound_empty", "stop:amount_missing"}) {
		t.Fatalf("%+v %v", res, err)
	}
	// No items at all is fine too.
	if res, err = e.svc.Check(t.Context(), doctor, domain.CheckInput{PatientID: patKen}); err != nil || !res.OK || res.Issues == nil || res.Passed == nil {
		t.Errorf("empty check: %+v %v", res, err)
	}
	// Shape errors are 422.
	for name, in := range map[string]domain.CheckInput{
		"patient_id":                              {},
		"weight_kg":                               {PatientID: patKen, WeightKg: func() *float64 { v := 900.0; return &v }()},
		"items[0].medicine_code":                  {PatientID: patKen, Items: []domain.Item{{MedicineCode: "lower"}}},
		"items[0].compound.form":                  {PatientID: patKen, Items: []domain.Item{{Compound: &domain.Compound{Form: "tincture"}}}},
		"items[0].doses_per_day":                  {PatientID: patKen, Items: []domain.Item{{DosesPerDay: intp(99)}}},
		"items[0].compound.ingredients[0].amount": {PatientID: patKen, Items: []domain.Item{{Compound: &domain.Compound{Form: "capsules", Ingredients: []domain.Ingredient{{Name: "x", Amount: strings.Repeat("9", 40)}}}}}},
	} {
		_, err := e.svc.Check(t.Context(), doctor, in)
		if _, ok := fields(t, err)[name]; !ok {
			t.Errorf("%s: want a field error, got %v", name, err)
		}
	}
	items := make([]domain.Item, domain.MaxItems+1)
	if _, err := e.svc.Check(t.Context(), doctor, domain.CheckInput{PatientID: patKen, Items: items}); fields(t, err)["items"] == "" {
		t.Errorf("too many items: %v", err)
	}
}

func TestCheckRolesAndFacility(t *testing.T) {
	e, _ := newRefEnv(t)
	for name, who := range map[string]authctx.Principal{"nurse": nurse, "admin": admin, "pharmacist": pharm, "no facility": {UserID: doctor.UserID, Role: "doctor"}} {
		if _, err := e.svc.Check(t.Context(), who, domain.CheckInput{PatientID: patKen}); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s: %v", name, err)
		}
	}
	n := len(e.au.Entries)
	if _, err := e.svc.Check(t.Context(), doctorB, domain.CheckInput{PatientID: patKen}); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("another facility's patient: %v", err)
	}
	if _, err := e.svc.Check(t.Context(), doctor, domain.CheckInput{PatientID: patBob}); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("a patient of another facility: %v", err)
	}
	if len(e.au.Entries) != n {
		t.Errorf("a refused check must not audit")
	}
}

func TestCheckWithoutEngine(t *testing.T) {
	e := newEnv(t, service.WithSafety(nil))
	if _, err := e.svc.Check(t.Context(), doctor, domain.CheckInput{PatientID: patKen}); !errors.Is(err, domain.ErrReferenceDown) {
		t.Errorf("%v", err)
	}
}

// Signing and the live check are the same function: whatever /check calls a stop, /sign refuses.
func TestSignRunsTheSameEngineAsCheck(t *testing.T) {
	e, _ := newRefEnv(t)
	ctx := t.Context()
	in := domain.DraftInput{PatientID: patKen, Items: []domain.Item{syrup(), paracetamolPowder("", "750")}}
	p, err := e.svc.Create(ctx, doctor, in)
	if err != nil {
		t.Fatal(err)
	}
	live, err := e.svc.Check(ctx, doctor, domain.CheckInput{PatientID: patKen, Items: in.Items})
	if err != nil || live.OK {
		t.Fatalf("live check: %+v %v", live, err)
	}
	_, err = e.svc.Sign(ctx, doctor, p.ID, paper())
	var sf *domain.SafetyFailedError
	if !errors.As(err, &sf) {
		t.Fatalf("sign must be refused, got %v", err)
	}
	if !slices.Equal(codes(sf.Issues), codes(domain.Blocking(live.Issues))) {
		t.Errorf("sign saw %v, check saw %v", codes(sf.Issues), codes(domain.Blocking(live.Issues)))
	}
	if got, _ := e.svc.Get(ctx, doctor, p.ID); got.Status != domain.StatusDraft {
		t.Errorf("a refused signature leaves the draft: %s", got.Status)
	}
	if e.signer.Calls != 0 {
		t.Errorf("a refused signature must not burn the signing token")
	}

	// Fix the dose: a clean draft signs, the warnings (none) are stored.
	if _, err := e.svc.Update(ctx, doctor, p.ID, domain.DraftInput{Items: []domain.Item{syrup(), paracetamolPowder("", "120")}}); err != nil {
		t.Fatal(err)
	}
	// The compound says Paracetamol and so does the syrup: still a stop (ingredient_also_prescribed).
	if _, err := e.svc.Sign(ctx, doctor, p.ID, paper()); !errors.As(err, &sf) || sf.Issues[0].Code != "ingredient_also_prescribed" {
		t.Fatalf("want ingredient_also_prescribed, got %v", err)
	}
	if _, err := e.svc.Update(ctx, doctor, p.ID, domain.DraftInput{Items: []domain.Item{paracetamolPowder("", "120")}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Sign(ctx, doctor, p.ID, paper()); err != nil {
		t.Fatalf("clean sign: %v", err)
	}
}

func TestFormulary(t *testing.T) {
	e, _ := newRefEnv(t)
	ctx := t.Context()

	// Without a patient nothing is annotated and nothing is audited (reference data).
	n := len(e.au.Entries)
	list, err := e.svc.Formulary(ctx, doctor, service.FormularyFilter{})
	if err != nil || len(list) != 4 || list[0].Name != "Amoxicillin syrup" || list[0].Blocked != nil || list[0].Unsuitable != nil || len(e.au.Entries) != n {
		t.Fatalf("plain formulary: %+v %v", list, err)
	}

	// With the 2 year old penicillin-allergic patient.
	list, err = e.svc.Formulary(ctx, doctor, service.FormularyFilter{PatientID: patKen})
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]domain.FormularyItem{}
	for _, it := range list {
		by[it.Code] = it
	}
	if b := by["AMOXICILLIN_SYR_125"].Blocked; b == nil || b.Code != "penicillin_allergy" || b.Message != "Hidden: penicillin allergy" {
		t.Errorf("amoxicillin: %+v", by["AMOXICILLIN_SYR_125"])
	}
	if u := by["CETIRIZINE_TAB_10"].Unsuitable; u == nil || u.Code != "min_age" || u.Message != "Not suitable under 6 years" {
		t.Errorf("cetirizine tablet: %+v", by["CETIRIZINE_TAB_10"])
	}
	if it := by["CETIRIZINE_SYR_5"]; it.Blocked != nil || it.Unsuitable != nil {
		t.Errorf("cetirizine syrup suits a 2 year old: %+v", it)
	}
	if a := lastAudit(e); a.Action != "rx.formulary_read" || a.PatientID != patKen || a.FacilityID != facA || fmt.Sprint(a.Metadata) != "map[results:4]" {
		t.Errorf("audit: %+v", a)
	}

	// Search, group, limit.
	if list, _ = e.svc.Formulary(ctx, doctor, service.FormularyFilter{Q: "CETIRIZINE"}); len(list) != 2 {
		t.Errorf("q: %d", len(list))
	}
	if list, _ = e.svc.Formulary(ctx, doctor, service.FormularyFilter{Group: "antibiotic"}); len(list) != 1 {
		t.Errorf("group: %d", len(list))
	}
	if list, _ = e.svc.Formulary(ctx, doctor, service.FormularyFilter{Limit: 2}); len(list) != 2 {
		t.Errorf("limit: %d", len(list))
	}

	// Another facility's patient is a 404 and leaks nothing; bad input is 422; other roles 403.
	if _, err := e.svc.Formulary(ctx, doctorB, service.FormularyFilter{PatientID: patKen}); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("other facility: %v", err)
	}
	if _, err := e.svc.Formulary(ctx, doctor, service.FormularyFilter{PatientID: patBob}); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("patient of facility B: %v", err)
	}
	if _, err := e.svc.Formulary(ctx, doctor, service.FormularyFilter{PatientID: "nope", Q: strings.Repeat("x", 200)}); len(fields(t, err)) != 2 {
		t.Errorf("validation: %v", err)
	}
	for _, who := range []authctx.Principal{nurse, admin, pharm} {
		if _, err := e.svc.Formulary(ctx, who, service.FormularyFilter{}); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s: %v", who.Role, err)
		}
	}
}

func TestFormularyStock(t *testing.T) {
	ref := rxtest.NewReference()
	stock := &rxtest.Stock{ByFacility: map[string]map[string]string{facA: {"PARACETAMOL_SYR_120": "48 bottles"}, facB: {"PARACETAMOL_SYR_120": "1 bottle"}}}
	e := newEnv(t, service.WithReference(ref), service.WithStock(stock))
	list, err := e.svc.Formulary(t.Context(), doctor, service.FormularyFilter{Q: "paracetamol"})
	if err != nil || len(list) != 1 || list[0].Stock != "48 bottles" {
		t.Fatalf("%+v %v", list, err)
	}
	if list, _ = e.svc.Formulary(t.Context(), doctor, service.FormularyFilter{Q: "amox"}); list[0].Stock != "" {
		t.Errorf("no stock row means no stock: %+v", list)
	}
}

func TestCompoundAgentsAndTemplates(t *testing.T) {
	e, ref := newRefEnv(t)
	ctx := t.Context()
	for _, who := range []authctx.Principal{doctor, pharm} {
		got, err := e.svc.CompoundAgents(ctx, who)
		if err != nil || len(got.Forms) != 2 || len(got.Agents) != 4 {
			t.Errorf("%s: %+v %v", who.Role, got, err)
		}
	}
	for _, who := range []authctx.Principal{nurse, admin} {
		if _, err := e.svc.CompoundAgents(ctx, who); !errors.Is(err, domain.ErrForbidden) {
			t.Errorf("%s: %v", who.Role, err)
		}
	}
	// A pharmacist reads the agents but nothing else here.
	if _, err := e.svc.Templates(ctx, pharm); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("pharmacist templates: %v", err)
	}

	ref.Own = []rxtest.OwnTemplate{{FacilityID: facA, OwnerID: doctor.UserID, Template: domain.Template{ID: "mine", Name: "Mine", Scope: "doctor"}}}
	if got, _ := e.svc.Templates(ctx, doctor); len(got) != 3 || got[2].ID != "mine" {
		t.Errorf("owner sees global and own: %+v", got)
	}
	if got, _ := e.svc.Templates(ctx, doctor2); len(got) != 2 {
		t.Errorf("another doctor of the facility sees only the global ones: %+v", got)
	}
	if got, _ := e.svc.Templates(ctx, doctorB); len(got) != 2 {
		t.Errorf("another facility: %+v", got)
	}
}

func TestFrequent(t *testing.T) {
	e, ref := newRefEnv(t)
	ctx := t.Context()
	add := func(fac, doc, code, name string, n int, compound bool) {
		for range n {
			ref.Signed = append(ref.Signed, rxtest.SignedLine{FacilityID: fac, DoctorID: doc, Code: code, Name: name, Compound: compound})
		}
	}
	add(facA, doctor.UserID, "PARACETAMOL_SYR_120", "Paracetamol syrup", 5, false)
	add(facA, doctor.UserID, "AMOXICILLIN_SYR_125", "Amoxicillin syrup", 2, false)
	add(facA, doctor.UserID, "", "Compound powder packets", 9, true)
	add(facA, doctor2.UserID, "ZINC", "Zinc", 50, false) // another doctor's
	add(facB, doctorB.UserID, "ORS", "ORS", 50, false)   // another facility's
	got, err := e.svc.Frequent(ctx, doctor, "", 0)
	if err != nil || len(got) != 2 || got[0].MedicineCode != "PARACETAMOL_SYR_120" || got[0].Count != 5 || got[1].Count != 2 {
		t.Fatalf("%+v %v", got, err)
	}
	if got, _ = e.svc.Frequent(ctx, doctor, "year", 1); len(got) != 1 {
		t.Errorf("limit: %+v", got)
	}
	if _, err := e.svc.Frequent(ctx, doctor, "decade", 1); fields(t, err)["period"] == "" {
		t.Errorf("period: %v", err)
	}
	if _, err := e.svc.Frequent(ctx, admin, "", 1); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("admin: %v", err)
	}
}

func TestReferenceNotWired(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	if _, err := e.svc.Formulary(ctx, doctor, service.FormularyFilter{}); !errors.Is(err, domain.ErrReferenceDown) {
		t.Errorf("formulary: %v", err)
	}
	if _, err := e.svc.CompoundAgents(ctx, doctor); !errors.Is(err, domain.ErrReferenceDown) {
		t.Errorf("agents: %v", err)
	}
	if _, err := e.svc.Templates(ctx, doctor); !errors.Is(err, domain.ErrReferenceDown) {
		t.Errorf("templates: %v", err)
	}
	if _, err := e.svc.Frequent(ctx, doctor, "", 0); !errors.Is(err, domain.ErrReferenceDown) {
		t.Errorf("frequent: %v", err)
	}
}
