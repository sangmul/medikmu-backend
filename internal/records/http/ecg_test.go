package recordshttp_test

import (
	"strings"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/records/domain"
	"github.com/sangmul/medikmu-backend/internal/records/recordstest"
)

const ecgJSON = `{"visit_id":"` + visKen + `","recorded_at":"2026-12-01T02:40:00Z","rate_bpm":88,"pr_ms":168,"qrs_ms":96,"qtc_ms":438,"rhythm":"Sinus",
	"inverted_t_leads":["V4","V5","V6"],"interpretation":"Sinus rhythm. T-wave inversion in V4 to V6. No ST elevation.","source_file_id":null}`

func TestEcgEndpoints(t *testing.T) {
	e := newEnv(t)
	doc := e.login(t, "dok@a.test", facA, "doctor", "dr. Sinta Wulandari, Sp.JP")
	doc2 := e.login(t, "dok2@a.test", facA, "doctor", "dr. Budi")
	nurse := e.login(t, "dewi@a.test", facA, "nurse", "Nurse Dewi")
	admin := e.login(t, "adm@a.test", facA, "admin", "Admin")
	docB := e.login(t, "dokb@b.test", facB, "doctor", "dr. Bob")
	base := "/api/v1/patients/" + patKen

	// create
	rec := e.do("POST", base+"/ecg", doc, ecgJSON)
	if rec.Code != 201 || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	m := decode(t, rec)
	id := m["id"].(string)
	by := m["created_by"].(map[string]any)
	leads := m["inverted_t_leads"].([]any)
	if rec.Header().Get("Location") != "/api/v1/ecg/"+id || m["patient_id"] != patKen || m["visit_id"] != visKen || m["recorded_at"] != "2026-12-01T02:40:00Z" ||
		m["rate_bpm"] != float64(88) || m["pr_ms"] != float64(168) || m["qrs_ms"] != float64(96) || m["qtc_ms"] != float64(438) || m["rhythm"] != "Sinus" ||
		len(leads) != 3 || leads[0] != "V4" || m["reviewed"] != false || m["reviewed_by"] != nil || m["reviewed_at"] != nil || m["source_file_url"] != nil ||
		by["full_name"] != "dr. Sinta Wulandari, Sp.JP" || !strings.HasPrefix(m["interpretation"].(string), "Sinus rhythm") {
		t.Fatalf("create body: %v", m)
	}

	// a device file
	pdf := "f0000000-0000-4000-8000-0000000000e1"
	p, _ := e.auth.VerifyAccessToken(doc)
	e.files.Add(recordstest.FakeFile{ID: pdf, Owner: p.UserID, Purpose: "medical_document", ContentType: "application/pdf", SizeBytes: 5000})
	rec = e.do("POST", base+"/ecg", doc, strings.Replace(ecgJSON, `"source_file_id":null`, `"source_file_id":"`+pdf+`"`, 1))
	withFile := decode(t, rec)
	if rec.Code != 201 || !strings.Contains(withFile["source_file_url"].(string), pdf) {
		t.Fatalf("with file: %d %s", rec.Code, rec.Body)
	}

	// validation and access
	cases := []struct {
		name, token, path, body string
		status                  int
		code, field             string
	}{
		{"rate out of range", doc, base, strings.Replace(ecgJSON, `"rate_bpm":88`, `"rate_bpm":301`, 1), 422, "invalid_request", "rate_bpm"},
		{"unknown lead", doc, base, strings.Replace(ecgJSON, `"V6"`, `"V7"`, 1), 422, "invalid_request", "inverted_t_leads[2]"},
		{"missing measure", doc, base, strings.Replace(ecgJSON, `"qtc_ms":438,`, ``, 1), 422, "invalid_request", "qtc_ms"},
		{"file twice", doc, base, strings.Replace(ecgJSON, `"source_file_id":null`, `"source_file_id":"`+pdf+`"`, 1), 422, "invalid_request", "source_file_id"},
		{"unknown json field", doc, base, `{"rate":1}`, 400, "invalid_request", ""},
		{"nurse", nurse, base, ecgJSON, 403, "forbidden", ""},
		{"admin", admin, base, ecgJSON, 403, "forbidden", ""},
		{"patient of another facility", docB, base, ecgJSON, 404, "not_found", ""},
		{"visit of another facility", doc, base, strings.Replace(ecgJSON, visKen, visBob, 1), 404, "not_found", ""},
	}
	for _, c := range cases {
		rec := e.do("POST", c.path+"/ecg", c.token, c.body)
		code, details := errOf(t, rec)
		if rec.Code != c.status || code != c.code || (c.field != "" && details[c.field] == nil) {
			t.Errorf("%s: %d %s %v", c.name, rec.Code, code, details)
		}
	}
	if rec := e.do("POST", base+"/ecg", "", ecgJSON); rec.Code != 401 {
		t.Errorf("no token: %d", rec.Code)
	}

	// list: newest first, paged
	rec = e.do("POST", base+"/ecg", doc2, strings.Replace(ecgJSON, "2026-12-01T02:40:00Z", "2026-11-01T02:40:00Z", 1))
	if rec.Code != 201 {
		t.Fatal(rec.Body)
	}
	rec = e.do("GET", base+"/ecg?limit=2", doc, "")
	l := decode(t, rec)
	data := l["data"].([]any)
	if rec.Code != 200 || len(data) != 2 || l["next_cursor"] == nil || data[0].(map[string]any)["recorded_at"].(string) < data[1].(map[string]any)["recorded_at"].(string) {
		t.Fatalf("list: %d %s", rec.Code, rec.Body)
	}
	rec = e.do("GET", base+"/ecg?limit=2&cursor="+l["next_cursor"].(string), doc, "")
	l2 := decode(t, rec)
	if len(l2["data"].([]any)) != 1 || l2["next_cursor"] != nil || l2["data"].([]any)[0].(map[string]any)["recorded_at"] != "2026-11-01T02:40:00Z" {
		t.Fatalf("page 2: %s", rec.Body)
	}
	for name, path := range map[string]string{"bad limit": "?limit=x", "limit too high": "?limit=101", "bad cursor": "?cursor=zzz"} {
		if rec := e.do("GET", base+"/ecg"+path, doc, ""); rec.Code != 422 {
			t.Errorf("%s: %d", name, rec.Code)
		}
	}

	// get / patch / review, roles and isolation
	if rec := e.do("GET", "/api/v1/ecg/"+id, doc2, ""); rec.Code != 200 || decode(t, rec)["id"] != id {
		t.Errorf("get: %d", rec.Code)
	}
	for _, tok := range []string{nurse, admin} {
		for _, call := range [][3]string{{"GET", "/api/v1/ecg/" + id, ""}, {"PATCH", "/api/v1/ecg/" + id, `{"interpretation":"x"}`}, {"POST", "/api/v1/ecg/" + id + "/review", `{}`}, {"GET", base + "/ecg", ""}} {
			if rec := e.do(call[0], call[1], tok, call[2]); rec.Code != 403 {
				t.Errorf("%s %s: %d", call[0], call[1], rec.Code)
			}
		}
	}
	for _, call := range [][3]string{{"GET", "/api/v1/ecg/" + id, ""}, {"PATCH", "/api/v1/ecg/" + id, `{"interpretation":"x"}`}, {"POST", "/api/v1/ecg/" + id + "/review", `{}`}, {"GET", base + "/ecg", ""}} {
		if rec := e.do(call[0], call[1], docB, call[2]); rec.Code != 404 {
			t.Errorf("facility B %s %s: %d", call[0], call[1], rec.Code)
		}
	}
	if rec := e.do("GET", "/api/v1/ecg/not-a-uuid", doc, ""); rec.Code != 404 {
		t.Errorf("bad id: %d", rec.Code)
	}

	rec = e.do("PATCH", "/api/v1/ecg/"+id, doc, `{"interpretation":"Sinus rhythm. T inversion V4-V6. Compare with ECG of 12 Mar 2026."}`)
	if rec.Code != 200 || !strings.Contains(decode(t, rec)["interpretation"].(string), "Compare") {
		t.Fatalf("patch: %d %s", rec.Code, rec.Body)
	}
	for name, body := range map[string]string{"missing": `{}`, "too long": `{"interpretation":"` + strings.Repeat("x", 2001) + `"}`} {
		if rec := e.do("PATCH", "/api/v1/ecg/"+id, doc, body); rec.Code != 422 {
			t.Errorf("patch %s: %d", name, rec.Code)
		}
	}

	rec = e.do("POST", "/api/v1/ecg/"+id+"/review", doc2, `{}`)
	r := decode(t, rec)
	if rec.Code != 200 || r["reviewed"] != true || r["reviewed_at"] == nil || r["reviewed_by"].(map[string]any)["full_name"] != "dr. Budi" {
		t.Fatalf("review: %d %s", rec.Code, rec.Body)
	}
	rec = e.do("POST", "/api/v1/ecg/"+id+"/review", doc, `{}`)
	if code, _ := errOf(t, rec); rec.Code != 409 || code != "already_reviewed" {
		t.Errorf("second review: %d %s", rec.Code, rec.Body)
	}
	if rec := e.do("POST", "/api/v1/ecg/"+id+"/review", doc, ``); rec.Code != 409 { // an empty body is the same request
		t.Errorf("empty body: %d", rec.Code)
	}
	rec = e.do("PATCH", "/api/v1/ecg/"+id, doc, `{"interpretation":"After review."}`)
	if rec.Code != 200 || decode(t, rec)["reviewed"] != true {
		t.Errorf("patch after review: %d %s", rec.Code, rec.Body)
	}

	got := strings.Join(e.audit.Actions(), " ")
	for _, want := range []string{"ecg.create", "ecg.read", "ecg.update", "ecg.review"} {
		if !strings.Contains(got, want) {
			t.Errorf("audit lacks %s: %s", want, got)
		}
	}
	for _, en := range e.audit.Entries {
		if strings.HasPrefix(en.Action, "ecg.") && (en.PatientID != patKen || en.FacilityID != facA) {
			t.Errorf("audit entry: %+v", en)
		}
	}
}

func TestTrendEndpoint(t *testing.T) {
	e := newEnv(t)
	doc := e.login(t, "dok@a.test", facA, "doctor", "dr. Anindya")
	nurse := e.login(t, "dewi@a.test", facA, "nurse", "Nurse Dewi")
	admin := e.login(t, "adm@a.test", facA, "admin", "Admin")
	docB := e.login(t, "dokb@b.test", facB, "doctor", "dr. Bob")
	base := "/api/v1/patients/" + patKen

	if rec := e.do("PUT", "/api/v1/visits/"+visKen+"/vitals", nurse, `{"weight_kg":70,"bp_sys":148,"bp_dia":92}`); rec.Code != 201 {
		t.Fatalf("vitals: %d %s", rec.Code, rec.Body)
	}
	e.labs.Add(facA, patKen, "hba1c", domain.LabPoint{Date: "2026-10-01", Value: 8.1, Unit: "%"})
	e.labs.Add(facA, patKen, "hba1c", domain.LabPoint{Date: "2026-12-01", Value: 7.6, Unit: "%"})

	rec := e.do("GET", base+"/trends?metric=bp", doc, "")
	m := decode(t, rec)
	series := m["series"].([]any)
	sys := series[0].(map[string]any)
	ref := m["reference"].([]any)[0].(map[string]any)
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" || m["metric"] != "bp" || m["unit"] != "mmHg" || len(series) != 2 || sys["name"] != "systolic" ||
		sys["points"].([]any)[0].(map[string]any)["value"] != float64(148) || sys["points"].([]any)[0].(map[string]any)["date"] != "2026-12-01" ||
		ref["label"] != "140 limit" || ref["value"] != float64(140) || ref["series"] != "systolic" {
		t.Fatalf("bp: %d %s", rec.Code, rec.Body)
	}
	rec = e.do("GET", base+"/trends?metric=lab:hba1c", doc, "")
	m = decode(t, rec)
	ref = m["reference"].([]any)[0].(map[string]any)
	pts := m["series"].([]any)[0].(map[string]any)["points"].([]any)
	if rec.Code != 200 || m["unit"] != "%" || ref["value"] != 7.0 || ref["series"] != nil || len(pts) != 2 || pts[0].(map[string]any)["date"] != "2026-10-01" {
		t.Fatalf("hba1c: %d %s", rec.Code, rec.Body)
	}
	e.labs.Add(facA, patKen, "hba1c", domain.LabPoint{Date: "2026-11-01", Value: 62, Unit: "mmol/mol"})
	if rec := e.do("GET", base+"/trends?metric=lab:hba1c", doc, ""); rec.Code != 422 {
		t.Errorf("unit mismatch: %d %s", rec.Code, rec.Body)
	} else if code, _ := errOf(t, rec); code != "unit_mismatch" {
		t.Errorf("code %s", code)
	}

	// nurse: vitals only
	if rec := e.do("GET", base+"/trends?metric=weight", nurse, ""); rec.Code != 200 {
		t.Errorf("nurse weight: %d", rec.Code)
	}
	for _, m := range []string{"lab:hba1c", "iop"} {
		if rec := e.do("GET", base+"/trends?metric="+m, nurse, ""); rec.Code != 403 {
			t.Errorf("nurse %s: %d", m, rec.Code)
		}
	}
	if rec := e.do("GET", base+"/trends?metric=bp", admin, ""); rec.Code != 403 {
		t.Errorf("admin: %d", rec.Code)
	}
	if rec := e.do("GET", base+"/trends?metric=bp", docB, ""); rec.Code != 404 {
		t.Errorf("facility B: %d", rec.Code)
	}
	if rec := e.do("GET", base+"/trends?metric=bp", "", ""); rec.Code != 401 {
		t.Errorf("no token: %d", rec.Code)
	}

	// errors
	rec = e.do("GET", base+"/trends?metric=bmi", doc, "")
	if code, details := errOf(t, rec); rec.Code != 422 || code != "unknown_metric" || details["metric"] == nil {
		t.Errorf("unknown metric: %d %s", rec.Code, rec.Body)
	}
	for name, q := range map[string]string{"no metric": "", "bad from": "metric=bp&from=2026-13-01", "bad limit": "metric=bp&limit=x", "zero limit": "metric=bp&limit=0", "limit too high": "metric=bp&limit=201"} {
		rec := e.do("GET", base+"/trends?"+q, doc, "")
		if code, _ := errOf(t, rec); rec.Code != 422 || code != "invalid_request" {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	if !strings.Contains(strings.Join(e.audit.Actions(), " "), "record.trend_read") {
		t.Errorf("audit: %v", e.audit.Actions())
	}
}

func specialtyBody(kind, data string) string {
	return `{"kind":"` + kind + `","visit_id":"` + visKen + `","data":` + data + `}`
}

func TestSpecialtyEndpoints(t *testing.T) {
	e := newEnv(t)
	doc := e.login(t, "dok@a.test", facA, "doctor", "dr. Rani Putri, Sp.KK")
	nurse := e.login(t, "dewi@a.test", facA, "nurse", "Nurse Dewi")
	admin := e.login(t, "adm@a.test", facA, "admin", "Admin")
	docB := e.login(t, "dokb@b.test", facB, "doctor", "dr. Bob")
	base := "/api/v1/patients/" + patKen + "/specialty-data"
	lesion := `{"lesions":[{"n":1,"site":"Forehead","type":"Papules, comedones","count":14,"severity":"moderate"}],"iga_score":3,"total_count":40,"photo_file_ids":["9d8c7b6a-5e4f-4a3b-8c2d-1e0f9a8b7c6d"]}`

	rec := e.do("POST", base, doc, specialtyBody("lesion_map", lesion))
	m := decode(t, rec)
	by := m["created_by"].(map[string]any)
	data := m["data"].(map[string]any)
	if rec.Code != 201 || rec.Header().Get("Cache-Control") != "no-store" || m["kind"] != "lesion_map" || m["patient_id"] != patKen || m["visit_id"] != visKen ||
		data["iga_score"] != float64(3) || by["full_name"] != "dr. Rani Putri, Sp.KK" || m["created_at"] == "" || m["id"] == "" {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}

	cases := []struct {
		name, token, body string
		status            int
		code, field       string
	}{
		{"unknown kind", doc, specialtyBody("nope", `{}`), 422, "invalid_request", "kind"},
		{"wrong enum", doc, specialtyBody("lesion_map", strings.Replace(lesion, `"moderate"`, `"bad"`, 1)), 422, "invalid_request", "data.lesions[0].severity"},
		{"missing field", doc, specialtyBody("care_plan", `{"items":[{"title":"Eye exam"}]}`), 422, "invalid_request", "data.items[0].status"},
		{"data missing", doc, `{"kind":"lesion_map"}`, 422, "invalid_request", "data"},
		{"data not an object", doc, specialtyBody("lesion_map", `"x"`), 422, "invalid_request", "data"},
		{"bad json", doc, `{"kind":`, 400, "invalid_request", ""},
		{"nurse", nurse, specialtyBody("lesion_map", lesion), 403, "forbidden", ""},
		{"admin", admin, specialtyBody("lesion_map", lesion), 403, "forbidden", ""},
		{"patient of another facility", docB, specialtyBody("lesion_map", lesion), 404, "not_found", ""},
		{"visit of another facility", doc, strings.Replace(specialtyBody("lesion_map", lesion), visKen, visBob, 1), 404, "not_found", ""},
	}
	for _, c := range cases {
		rec := e.do("POST", base, c.token, c.body)
		code, details := errOf(t, rec)
		if rec.Code != c.status || code != c.code || (c.field != "" && details[c.field] == nil) {
			t.Errorf("%s: %d %s %v", c.name, rec.Code, code, details)
		}
	}

	// every kind of the issue is accepted
	for kind, doc2 := range map[string]string{
		"eye_exam":       `{"od":{"va_without":"6/24","iop_mmhg":26,"cup_disc":0.7},"os":{"iop_mmhg":24}}`,
		"tests_ordered":  `{"items":[{"title":"Visual field","sub":"Both eyes","status":"ordered"}]}`,
		"mental_status":  `{"areas":[{"area":"Appearance","finding":"Neat"}],"phq9":12,"gad7":10}`,
		"safety_plan":    `{"risk_level":"low","updated_on":"2026-12-02","emergency_contacts":[{"name":"Ibu Retno","phone":"+6281233001122"}],"crisis_line":"119 ext. 8"}`,
		"risk_scores":    `{"heart_risk_10y_pct":24,"echo_ef_pct":48,"echo_on":"2026-03-12"}`,
		"care_plan":      `{"items":[{"title":"Foot exam","status":"do_today"}]}`,
		"treatment_plan": `{"items":[{"tooth":"24","treatment":"Composite filling","visit_label":"Today","cost_idr":350000}]}`,
	} {
		if rec := e.do("POST", base, doc, specialtyBody(kind, doc2)); rec.Code != 201 {
			t.Errorf("%s: %d %s", kind, rec.Code, rec.Body)
		}
	}

	// list: newest first, kind required
	rec = e.do("POST", base, doc, specialtyBody("lesion_map", strings.Replace(lesion, `"iga_score":3`, `"iga_score":2`, 1)))
	if rec.Code != 201 {
		t.Fatal(rec.Body)
	}
	rec = e.do("GET", base+"?kind=lesion_map", doc, "")
	l := decode(t, rec)
	rows := l["data"].([]any)
	if rec.Code != 200 || len(rows) != 2 || rows[0].(map[string]any)["data"].(map[string]any)["iga_score"] != float64(2) || l["next_cursor"] != nil {
		t.Fatalf("list: %d %s", rec.Code, rec.Body)
	}
	rec = e.do("GET", base+"?kind=lesion_map&limit=1", doc, "")
	l = decode(t, rec)
	if len(l["data"].([]any)) != 1 || l["next_cursor"] == nil {
		t.Fatalf("page 1: %s", rec.Body)
	}
	rec = e.do("GET", base+"?kind=lesion_map&limit=1&cursor="+l["next_cursor"].(string), doc, "")
	if l = decode(t, rec); len(l["data"].([]any)) != 1 || l["next_cursor"] != nil || l["data"].([]any)[0].(map[string]any)["data"].(map[string]any)["iga_score"] != float64(3) {
		t.Fatalf("page 2: %s", rec.Body)
	}
	for name, c := range map[string]struct {
		token, q string
		status   int
	}{
		"kind missing": {doc, "", 422}, "unknown kind": {doc, "?kind=nope", 422}, "bad limit": {doc, "?kind=lesion_map&limit=x", 422},
		"nurse": {nurse, "?kind=lesion_map", 403}, "admin": {admin, "?kind=lesion_map", 403}, "facility B": {docB, "?kind=lesion_map", 404}, "no token": {"", "?kind=lesion_map", 401},
	} {
		if rec := e.do("GET", base+c.q, c.token, ""); rec.Code != c.status {
			t.Errorf("%s: %d", name, rec.Code)
		}
	}
	got := strings.Join(e.audit.Actions(), " ")
	if !strings.Contains(got, "specialty_data.create") || !strings.Contains(got, "specialty_data.read") {
		t.Errorf("audit: %s", got)
	}
}
