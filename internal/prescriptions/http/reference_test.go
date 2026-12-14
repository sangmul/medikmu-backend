package rxhttp_test

import (
	"strings"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/prescriptions/domain"
)

func TestCheckEndpoint(t *testing.T) {
	e := newEnv(t)
	doc := e.login(t, "anindya@a.test", facA, "doctor", "dr. Anindya")
	e.safety.Issues = []domain.SafetyIssue{
		{ItemIndex: 0, Level: "stop", Code: "penicillin_allergy", Message: "A penicillin-class medicine is on the list.", ItemID: "c1"},
		{ItemIndex: 1, Level: "stop", Code: "max_dose_exceeded", Message: "too much", ItemID: "c2", Ingredient: "PARACETAMOL"},
		{ItemIndex: -1, Level: "warning", Code: "weight_unknown", Message: "no weight"},
	}
	e.safety.Passed = []string{"allergy_checked"}
	body := `{"patient_id":"` + patKen + `","weight_kg":11.8,"items":[
	  {"id":"c1","medicine_code":"AMOXICILLIN_SYR_125","name":"Amoxicillin syrup","dose":"5 mL","frequency":"3 times a day","doses_per_day":3,"duration":"5 days","quantity":"1 bottle","compound":null},
	  {"id":"c2","name":"Compound","dose":"1 packet","frequency":"3 times a day","duration":"3 days","quantity_count":10,
	   "compound":{"form":"powder_packets","ingredients":[{"agent_code":"PARACETAMOL","name":"Paracetamol","amount":"250"}]}}]}`
	rec := e.handler("POST", "/api/v1/prescriptions/check", doc, body)
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("%d %s %v", rec.Code, rec.Body, rec.Header())
	}
	m := decode(t, rec)
	issues := m["issues"].([]any)
	if m["ok"] != false || len(issues) != 3 {
		t.Fatalf("%v", m)
	}
	first, second, third := issues[0].(map[string]any), issues[1].(map[string]any), issues[2].(map[string]any)
	if first["severity"] != "stop" || first["code"] != "penicillin_allergy" || first["item_id"] != "c1" || first["ingredient"] != nil ||
		second["ingredient"] != "PARACETAMOL" || second["item_id"] != "c2" || third["severity"] != "warn" || third["item_id"] != nil {
		t.Errorf("issues: %v", issues)
	}
	if nc := m["not_checked"].([]any); len(nc) != 1 || nc[0] != "interactions" {
		t.Errorf("not_checked: %v", m["not_checked"])
	}
	if p := m["passed"].([]any); len(p) != 1 || p[0] != "allergy_checked" {
		t.Errorf("passed: %v", m["passed"])
	}
	// The client's line ids and the compound reached the checker.
	seen := e.safety.Seen[len(e.safety.Seen)-1]
	if len(seen.Items) != 2 || seen.Items[0].ID != "c1" || seen.Items[1].Compound == nil || seen.Items[1].Compound.Ingredients[0].Amount != "250" ||
		seen.WeightKg == nil || *seen.WeightKg != 11.8 {
		t.Errorf("checker input: %+v", seen)
	}

	// A warning only is ok:true.
	e.safety.Issues = e.safety.Issues[2:]
	if m = decode(t, e.handler("POST", "/api/v1/prescriptions/check", doc, `{"patient_id":"`+patKen+`","items":[]}`)); m["ok"] != true {
		t.Errorf("warnings do not block: %v", m)
	}
	// No issues: empty arrays, never null.
	e.safety.Issues, e.safety.Passed = nil, nil
	rec = e.handler("POST", "/api/v1/prescriptions/check", doc, `{"patient_id":"`+patKen+`","items":[]}`)
	if !strings.Contains(rec.Body.String(), `"issues":[]`) || !strings.Contains(rec.Body.String(), `"passed":[]`) {
		t.Errorf("empty arrays expected: %s", rec.Body)
	}

	// Errors.
	if rec := e.handler("POST", "/api/v1/prescriptions/check", doc, `{"patient_id":"`+patBob+`","items":[]}`); rec.Code != 404 {
		t.Errorf("another facility's patient: %d", rec.Code)
	}
	if rec := e.handler("POST", "/api/v1/prescriptions/check", doc, `{"items":[]}`); rec.Code != 422 {
		t.Errorf("missing patient: %d", rec.Code)
	}
	if rec := e.handler("POST", "/api/v1/prescriptions/check", doc, `{nope`); rec.Code != 400 {
		t.Errorf("bad json: %d", rec.Code)
	}
	if rec := e.handler("POST", "/api/v1/prescriptions/check", "", `{}`); rec.Code != 401 {
		t.Errorf("no token: %d", rec.Code)
	}
	nurse := e.login(t, "nina@a.test", facA, "nurse", "Nina")
	if rec := e.handler("POST", "/api/v1/prescriptions/check", nurse, `{"patient_id":"`+patKen+`"}`); rec.Code != 403 {
		t.Errorf("nurse: %d", rec.Code)
	}
}

func TestReferenceEndpoints(t *testing.T) {
	e := newEnv(t)
	doc := e.login(t, "anindya@a.test", facA, "doctor", "dr. Anindya")
	pharm := e.login(t, "pia@a.test", facA, "pharmacist", "Pia")
	nurse := e.login(t, "nina@a.test", facA, "nurse", "Nina")
	admin := e.login(t, "adi@a.test", facA, "admin", "Adi")

	// Formulary.
	rec := e.handler("GET", "/api/v1/formulary?patient_id="+patKen+"&q=cetirizine&limit=5", doc, "")
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	data := decode(t, rec)["data"].([]any)
	if len(data) != 2 {
		t.Fatalf("data: %v", data)
	}
	tab := data[1].(map[string]any) // Cetirizine tablet
	if tab["code"] != "CETIRIZINE_TAB_10" || tab["min_age_years"] != float64(6) || tab["blocked"] != nil || tab["stock"] != nil ||
		tab["unsuitable"].(map[string]any)["code"] != "min_age" || tab["default_doses_per_day"] != float64(1) || tab["penicillin"] != false ||
		tab["strength"] != "10 mg" || tab["default_instructions"] == nil {
		t.Errorf("tablet: %v", tab)
	}
	rec = e.handler("GET", "/api/v1/formulary?q=amox", doc, "")
	amox := decode(t, rec)["data"].([]any)[0].(map[string]any)
	if amox["penicillin"] != true || amox["blocked"] != nil || amox["unsuitable"] != nil || amox["min_age_years"] != nil {
		t.Errorf("amoxicillin without a patient: %v", amox)
	}
	if rec := e.handler("GET", "/api/v1/formulary?patient_id="+patBob, doc, ""); rec.Code != 404 {
		t.Errorf("patient of facility B: %d", rec.Code)
	}
	if rec := e.handler("GET", "/api/v1/formulary?patient_id=zzz", doc, ""); rec.Code != 422 {
		t.Errorf("bad patient id: %d", rec.Code)
	}
	for name, tok := range map[string]string{"nurse": nurse, "admin": admin, "pharmacist": pharm} {
		if rec := e.handler("GET", "/api/v1/formulary", tok, ""); rec.Code != 403 {
			t.Errorf("formulary as %s: %d", name, rec.Code)
		}
	}
	if rec := e.handler("GET", "/api/v1/formulary", "", ""); rec.Code != 401 {
		t.Errorf("no token: %d", rec.Code)
	}

	// Compound agents: doctor and pharmacist.
	for name, tok := range map[string]string{"doctor": doc, "pharmacist": pharm} {
		rec := e.handler("GET", "/api/v1/compound-agents", tok, "")
		m := decode(t, rec)
		if rec.Code != 200 || len(m["forms"].([]any)) != 2 || len(m["agents"].([]any)) != 4 {
			t.Fatalf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	m := decode(t, e.handler("GET", "/api/v1/compound-agents", doc, ""))
	form := m["forms"].([]any)[0].(map[string]any)
	agent := m["agents"].([]any)[1].(map[string]any)
	if form["code"] != "powder_packets" || form["counted"] != true || form["defaults"].(map[string]any)["quantity"] != "10 packets" ||
		agent["code"] != "AMBROXOL" || agent["max_mg_per_kg_day"] != 1.6 || agent["min_age_years"] != float64(2) || agent["typical_amount"] != "5" {
		t.Errorf("forms/agents: %v / %v", form, agent)
	}
	if hc := m["agents"].([]any)[3].(map[string]any); hc["max_mg_per_kg_day"] != nil || hc["topical"] != true {
		t.Errorf("topical agent: %v", hc)
	}
	for name, tok := range map[string]string{"nurse": nurse, "admin": admin} {
		if rec := e.handler("GET", "/api/v1/compound-agents", tok, ""); rec.Code != 403 {
			t.Errorf("agents as %s: %d", name, rec.Code)
		}
	}

	// Templates.
	rec = e.handler("GET", "/api/v1/prescription-templates", doc, "")
	tpls := decode(t, rec)["data"].([]any)
	if rec.Code != 200 || len(tpls) != 2 || tpls[1].(map[string]any)["id"] != "global:blank" || !strings.Contains(rec.Body.String(), `"medicine_codes":[]`) ||
		tpls[0].(map[string]any)["scope"] != "global" {
		t.Errorf("templates: %d %s", rec.Code, rec.Body)
	}
	if rec := e.handler("GET", "/api/v1/prescription-templates", pharm, ""); rec.Code != 403 {
		t.Errorf("templates as pharmacist: %d", rec.Code)
	}

	// Frequent: the literal path must not be taken for a prescription id.
	rec = e.handler("GET", "/api/v1/prescriptions/frequent?period=week&limit=2", doc, "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"data":[]`) {
		t.Errorf("frequent: %d %s", rec.Code, rec.Body)
	}
	if rec := e.handler("GET", "/api/v1/prescriptions/frequent?period=decade", doc, ""); rec.Code != 422 {
		t.Errorf("bad period: %d", rec.Code)
	}
	if rec := e.handler("GET", "/api/v1/prescriptions/frequent", admin, ""); rec.Code != 403 {
		t.Errorf("frequent as admin: %d", rec.Code)
	}
	// And a real id still reaches the prescription handler.
	if rec := e.handler("GET", "/api/v1/prescriptions/"+patKen, doc, ""); rec.Code != 404 {
		t.Errorf("get by id: %d", rec.Code)
	}
}
