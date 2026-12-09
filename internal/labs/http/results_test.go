package labshttp_test

import (
	"fmt"
	"net/url"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/labs/domain"
)

func TestResultEndpoints(t *testing.T) {
	e := newEnv(t)
	doc, docID := e.login(t, "dok@a.test", facA, "doctor", "dr. Anindya")
	nurse, _ := e.login(t, "dewi@a.test", facA, "nurse", "Nurse Dewi")
	staff, _ := e.login(t, "rina@a.test", facA, "staff", "Rina")
	docB, _ := e.login(t, "dokb@b.test", facB, "doctor", "dr. B")
	nurseB, _ := e.login(t, "nb@b.test", facB, "nurse", "Nurse B")
	e.visits.Add(facA, domain.VisitRef{ID: visKen, PatientID: patKen, DoctorID: docID, Status: "in_room"})
	e.store.People[patKen] = "Salsabila"

	order := func(dest, tests string) map[string]string {
		t.Helper()
		extra := ""
		if dest == "external" {
			extra = `,"external_lab_name":"Prodia"`
		}
		rec := e.handler("POST", "/api/v1/lab-orders", doc, fmt.Sprintf(`{"patient_id":%q,"visit_id":%q,"tests":%s,"priority":"routine","destination":%q,"wait_for_visit":true%s}`, patKen, visKen, tests, dest, extra))
		if rec.Code != 201 {
			t.Fatalf("order: %d %s", rec.Code, rec.Body)
		}
		ids := map[string]string{}
		for _, it := range decode(t, rec)["items"].([]any) {
			m := it.(map[string]any)
			ids[m["test_code"].(string)] = m["result_id"].(string)
		}
		return ids
	}
	ids := order("internal", `["CBC","CRP"]`)
	cbc, crp := "/api/v1/lab-results/"+ids["CBC"], "/api/v1/lab-results/"+ids["CRP"]

	// The worklist: pending results with their counts; staff and unauthenticated callers get nothing.
	rec := e.handler("GET", "/api/v1/lab-results?status=pending", nurse, "")
	m := decode(t, rec)
	data, _ := m["data"].([]any)
	counts, _ := m["counts"].(map[string]any)
	if rec.Code != 200 || len(data) != 2 || rec.Header().Get("Cache-Control") != "no-store" || m["next_cursor"] != nil ||
		counts["all"] != float64(2) || counts["pending"] != float64(2) || counts["to_review"] != float64(0) || counts["abnormal"] != float64(0) || counts["reviewed"] != float64(0) {
		t.Fatalf("worklist: %d %s", rec.Code, rec.Body)
	}
	row := data[0].(map[string]any)
	for _, k := range []string{"id", "accession", "order_id", "order_number", "patient", "test_code", "test_name", "status", "flag", "reviewed", "priority", "destination", "external_lab_name", "wait_for_visit", "collected_at", "resulted_at"} {
		if _, ok := row[k]; !ok {
			t.Errorf("summary lacks %q: %v", k, row)
		}
	}
	if row["flag"] != nil || row["status"] != "waiting_for_sample" || row["wait_for_visit"] != true || row["patient"].(map[string]any)["full_name"] != "Salsabila" || row["resulted_at"] != nil {
		t.Errorf("summary: %v", row)
	}
	if rec := e.handler("GET", "/api/v1/lab-results", staff, ""); rec.Code != 403 {
		t.Errorf("staff lists: %d", rec.Code)
	}
	if rec := e.handler("GET", "/api/v1/lab-results", "", ""); rec.Code != 401 {
		t.Errorf("anonymous lists: %d", rec.Code)
	}
	for _, q := range []string{"status=done", "limit=0", "limit=101", "from=nope", "patient_id=x", "cursor=%25%25"} {
		if rec := e.handler("GET", "/api/v1/lab-results?"+q, doc, ""); rec.Code != 422 {
			t.Errorf("%s: %d %s", q, rec.Code, rec.Body)
		}
	}

	// Entry: unknown fields are refused, the flag is computed, rules answer with their own codes.
	put := func(path, tok, body string) (int, string, map[string]any, map[string]any) {
		rec := e.handler("PUT", path+"/result", tok, body)
		m := decode(t, rec)
		code, details := errOf(t, rec)
		return rec.Code, code, details, m
	}
	if c, code, _, _ := put(cbc, nurse, `{"values":[{"analyte_code":"HGB","value":10.1}],"flag":"normal"}`); c != 400 || code != "invalid_request" {
		t.Errorf("client flag: %d %s", c, code)
	}
	if c, code, _, _ := put(cbc, nurse, `{"values":[{"analyte_code":"HGB","value":10.1,"flag":"high"}]}`); c != 400 || code != "invalid_request" {
		t.Errorf("client value flag: %d %s", c, code)
	}
	if c, code, d, _ := put(cbc, nurse, `{"values":[{"analyte_code":"HGB","value":"abc"}]}`); c != 422 || code != "invalid_request" || d["values[0].value"] != "must be a number" {
		t.Errorf("string value: %d %s %v", c, code, d)
	}
	if c, _, d, _ := put(cbc, nurse, `{"values":[{"analyte_code":"HGB"}]}`); c != 422 || d["values[0].value"] != "must be a number" {
		t.Errorf("missing value: %d %v", c, d)
	}
	if c, _, d, _ := put(cbc, nurse, `{"values":[{"analyte_code":"HGB","value":null}]}`); c != 422 || d["values[0].value"] != "must be a number" {
		t.Errorf("null value: %d %v", c, d)
	}
	if c, _, d, _ := put(cbc, nurse, `{"values":[{"analyte_code":"HGB","value":-3}]}`); c != 422 || d["values[0].value"] == "" {
		t.Errorf("negative: %d %v", c, d)
	}
	if c, code, d, _ := put(cbc, nurse, `{"values":[]}`); c != 422 || code != "values_incomplete" || d["HGB"] != "required" {
		t.Errorf("incomplete: %d %s %v", c, code, d)
	}
	if c, code, d, _ := put(crp, nurse, `{"comment":"x"}`); c != 422 || code != "assessment_required" || d["assessment"] != "required" {
		t.Errorf("assessment: %d %s %v", c, code, d)
	}
	if c, _, _, _ := put(cbc, doc, `{"values":[{"analyte_code":"HGB","value":10.1}]}`); c != 403 {
		t.Errorf("doctor enters: %d", c)
	}
	if c, _, _, _ := put(cbc, staff, `{"values":[{"analyte_code":"HGB","value":10.1}]}`); c != 403 {
		t.Errorf("staff enters internal: %d", c)
	}
	if c, _, _, _ := put(cbc, nurseB, `{"values":[{"analyte_code":"HGB","value":10.1}]}`); c != 404 {
		t.Errorf("another facility enters: %d", c)
	}
	if rec := e.handler("PUT", "/api/v1/lab-results/nope/result", nurse, `{}`); rec.Code != 404 {
		t.Errorf("bad id: %d", rec.Code)
	}
	if c, _, _, _ := put(cbc, nurse, `not json`); c != 400 {
		t.Errorf("not json: %d", c)
	}

	// Review of a result that is not in yet.
	if rec := e.handler("POST", crp+"/review", doc, `{}`); rec.Code != 409 {
		t.Errorf("review pending: %d", rec.Code)
	} else if code, _ := errOf(t, rec); code != "result_pending" {
		t.Errorf("code %s", code)
	}

	c, _, _, body := put(cbc, nurse, `{"values":[{"analyte_code":"hgb","value":10.1}],"comment":"Mild anemia."}`)
	if c != 200 || body["status"] != "resulted" || body["flag"] != "abnormal" || body["lab_comment"] != "Mild anemia." || body["reviewed"] != false || body["result_file"] != nil ||
		body["reviewed_by"] != nil || body["interpretation"] != "" || body["collected_at"] == nil || body["resulted_at"] == nil {
		t.Fatalf("entered: %d %v", c, body)
	}
	v := body["values"].([]any)[0].(map[string]any)
	if v["analyte_code"] != "HGB" || v["value"] != 10.1 || v["flag"] != "low" || v["ref_low"] != float64(11) || v["unit"] != "g/dL" {
		t.Errorf("value: %v", v)
	}
	if by := body["entered_by"].(map[string]any); by["full_name"] != "Nurse Dewi" {
		t.Errorf("entered_by: %v", by)
	}
	if p := body["patient"].(map[string]any); p["sex"] != "F" || p["id"] != patKen || p["birth_date"] != "2019-02-11" {
		t.Errorf("patient: %v", p)
	}
	if visitStatus := e.visits.Status(visKen); visitStatus != "at_lab" {
		t.Errorf("visit %s while CRP is out", visitStatus)
	}
	if c, _, _, body := put(crp, nurse, `{"assessment":"normal"}`); c != 200 || body["flag"] != "normal" || len(body["values"].([]any)) != 0 {
		t.Errorf("enter by eye: %d %v", c, body)
	}
	if st := e.visits.Status(visKen); st != "back_from_lab" {
		t.Errorf("visit %s after the last held result", st)
	}

	// Reading.
	rec = e.handler("GET", cbc, doc, "")
	body = decode(t, rec)
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" || body["reason"] != "" || len(body["values"].([]any)) != 1 {
		t.Fatalf("get: %d %s", rec.Code, rec.Body)
	}
	if rec := e.handler("GET", cbc, staff, ""); rec.Code != 403 {
		t.Errorf("staff reads: %d", rec.Code)
	}
	if rec := e.handler("GET", cbc, docB, ""); rec.Code != 404 {
		t.Errorf("another facility reads: %d", rec.Code)
	}
	counts = decode(t, e.handler("GET", "/api/v1/lab-results?status=abnormal", doc, ""))["counts"].(map[string]any)
	if counts["all"] != float64(2) || counts["to_review"] != float64(2) || counts["abnormal"] != float64(1) || counts["pending"] != float64(0) {
		t.Errorf("counts: %v", counts)
	}
	if l := decode(t, e.handler("GET", "/api/v1/lab-results?status=abnormal", doc, ""))["data"].([]any); len(l) != 1 || l[0].(map[string]any)["test_code"] != "CBC" {
		t.Errorf("abnormal tab: %v", l)
	}
	// Pages: limit 1 gives a cursor that leads to the rest.
	p1 := decode(t, e.handler("GET", "/api/v1/lab-results?limit=1", doc, ""))
	cur, _ := p1["next_cursor"].(string)
	if cur == "" || len(p1["data"].([]any)) != 1 {
		t.Fatalf("page 1: %v", p1)
	}
	p2 := decode(t, e.handler("GET", "/api/v1/lab-results?limit=1&cursor="+url.QueryEscape(cur), doc, ""))
	if p2["next_cursor"] != nil || len(p2["data"].([]any)) != 1 || p2["data"].([]any)[0].(map[string]any)["id"] == p1["data"].([]any)[0].(map[string]any)["id"] {
		t.Errorf("page 2: %v", p2)
	}
	if l := decode(t, e.handler("GET", "/api/v1/lab-results", docB, "")); len(l["data"].([]any)) != 0 || l["counts"].(map[string]any)["all"] != float64(0) {
		t.Errorf("another facility lists: %v", l)
	}

	// Review: doctor only, once.
	if rec := e.handler("POST", cbc+"/review", nurse, `{"interpretation":"x"}`); rec.Code != 403 {
		t.Errorf("nurse reviews: %d", rec.Code)
	}
	if rec := e.handler("POST", cbc+"/review", docB, `{}`); rec.Code != 404 {
		t.Errorf("another facility reviews: %d", rec.Code)
	}
	if rec := e.handler("POST", cbc+"/review", doc, `{"interpretation":"Mild anemia, will recheck in 2 weeks.","extra":1}`); rec.Code != 400 {
		t.Errorf("unknown field: %d", rec.Code)
	}
	rec = e.handler("POST", cbc+"/review", doc, `{"interpretation":"Mild anemia, will recheck in 2 weeks."}`)
	body = decode(t, rec)
	if rec.Code != 200 || body["reviewed"] != true || body["interpretation"] != "Mild anemia, will recheck in 2 weeks." || body["reviewed_by"].(map[string]any)["id"] != docID || body["reviewed_at"] == nil {
		t.Fatalf("review: %d %s", rec.Code, rec.Body)
	}
	if rec := e.handler("POST", cbc+"/review", doc, ``); rec.Code != 409 {
		t.Errorf("review twice: %d", rec.Code)
	} else if code, _ := errOf(t, rec); code != "already_reviewed" {
		t.Errorf("code %s", code)
	}
	if c, code, _, _ := put(cbc, nurse, `{"values":[{"analyte_code":"HGB","value":12}]}`); c != 409 || code != "already_reviewed" {
		t.Errorf("enter after review: %d %s", c, code)
	}
	if rec := e.handler("POST", crp+"/review", doc, ``); rec.Code != 200 {
		t.Errorf("review without a body: %d", rec.Code)
	}

	// An outside upload without a files module.
	ext := order("external", `["CRP"]`)
	if c, code, _, _ := put("/api/v1/lab-results/"+ext["CRP"], nurse, `{"result_file_id":"f0000000-0000-4000-8000-0000000000f1"}`); c != 503 || code != "files_unavailable" {
		t.Errorf("no files module: %d %s", c, code)
	}

	// Lab values of a patient.
	rec = e.handler("GET", "/api/v1/patients/"+patKen+"/lab-values?analyte_code=hgb", nurse, "")
	pts := decode(t, rec)["data"].([]any)
	if rec.Code != 200 || len(pts) != 1 || pts[0].(map[string]any)["analyte_code"] != "HGB" || pts[0].(map[string]any)["flag"] != "low" || pts[0].(map[string]any)["result_id"] != ids["CBC"] ||
		pts[0].(map[string]any)["date"] != "2026-12-02" {
		t.Fatalf("values: %d %s", rec.Code, rec.Body)
	}
	if l := decode(t, e.handler("GET", "/api/v1/patients/"+patKen+"/lab-values?latest=true", doc, ""))["data"].([]any); len(l) != 1 {
		t.Errorf("latest: %v", l)
	}
	if rec := e.handler("GET", "/api/v1/patients/"+patKen+"/lab-values", doc, ""); rec.Code != 422 {
		t.Errorf("neither analyte nor latest: %d", rec.Code)
	}
	if rec := e.handler("GET", "/api/v1/patients/"+patKen+"/lab-values?latest=maybe", doc, ""); rec.Code != 422 {
		t.Errorf("latest=maybe: %d", rec.Code)
	}
	if rec := e.handler("GET", "/api/v1/patients/"+patKen+"/lab-values?latest=true", staff, ""); rec.Code != 403 {
		t.Errorf("staff: %d", rec.Code)
	}
	if rec := e.handler("GET", "/api/v1/patients/"+patKen+"/lab-values?latest=true", docB, ""); rec.Code != 404 {
		t.Errorf("another facility: %d", rec.Code)
	}

	// Audit: ids and codes only.
	seen := map[string]bool{}
	for _, a := range e.audit.Entries {
		seen[a.Action] = true
		if a.Action == "lab.result.enter" && (a.Metadata["values"] != nil || a.Metadata["comment"] != nil) {
			t.Errorf("audit leaks: %v", a.Metadata)
		}
	}
	for _, want := range []string{"lab.result.list", "lab.result.read", "lab.result.enter", "lab.result.review", "lab.value.read"} {
		if !seen[want] {
			t.Errorf("no audit row %s", want)
		}
	}
}
