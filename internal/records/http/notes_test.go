package recordshttp_test

import (
	"strings"
	"testing"
)

func TestNoteEndpoints(t *testing.T) {
	e := newEnv(t)
	doc := e.login(t, "dok@a.test", facA, "doctor", "dr. Anindya")
	doc2 := e.login(t, "dok2@a.test", facA, "doctor", "dr. Budi")
	nurse := e.login(t, "dewi@a.test", facA, "nurse", "Nurse Dewi")
	docB := e.login(t, "dokb@b.test", facB, "doctor", "dr. Bob")
	base := "/api/v1/patients/" + patKen

	// create: specialty defaults to the profile specialty (general practice here), Location header, no-store.
	rec := e.do("POST", base+"/records", doc, `{"visit_id":"`+visKen+`","sections":{"cc":"Cough","ex":"Chest clear"}}`)
	if rec.Code != 201 || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	m := decode(t, rec)
	id := m["id"].(string)
	if rec.Header().Get("Location") != "/api/v1/records/"+id || m["status"] != "draft" || m["version"] != float64(1) || m["specialty"] != "general_practice" ||
		m["visit_id"] != visKen || m["signed_at"] != nil || m["signed_by"] != nil || len(m["addenda"].([]any)) != 0 ||
		m["doctor"].(map[string]any)["full_name"] != "dr. Anindya" {
		t.Fatalf("create body: %v", m)
	}

	// errors of create
	rec = e.do("POST", base+"/records", doc2, `{"visit_id":"`+visKen+`"}`)
	c, d := errOf(t, rec)
	if rec.Code != 409 || c != "record_exists" || d["record_id"] != id {
		t.Errorf("record_exists: %d %s %v", rec.Code, c, d)
	}
	rec = e.do("POST", base+"/records", doc, `{"specialty":"pediatrics","sections":{"xx":"a","s":"`+strings.Repeat("a", 4001)+`"}}`)
	c, d = errOf(t, rec)
	if rec.Code != 422 || c != "invalid_request" || d["sections.xx"] != "unknown section for pediatrics" || d["sections.s"] != "must be 4000 characters or less" {
		t.Errorf("validation: %d %s %v", rec.Code, c, d)
	}
	if rec := e.do("POST", base+"/records", doc, `{"sections":"x"}`); rec.Code != 400 {
		t.Errorf("malformed: %d", rec.Code)
	}
	if rec := e.do("POST", "/api/v1/patients/"+patBob+"/records", doc, `{}`); rec.Code != 404 {
		t.Errorf("other facility patient: %d", rec.Code)
	}

	// get: the record plus context arrays
	rec = e.do("GET", "/api/v1/records/"+id, doc2, "")
	m = decode(t, rec)
	if rec.Code != 200 || m["vitals"] != nil || len(m["diagnoses"].([]any)) != 0 || len(m["prescription_ids"].([]any)) != 0 ||
		len(m["lab_order_ids"].([]any)) != 0 || len(m["sketch_ids"].([]any)) != 0 || m["sections"].(map[string]any)["cc"] != "Cough" {
		t.Fatalf("get: %d %v", rec.Code, m)
	}

	// patch: partial, null clears, stale version, other author
	rec = e.do("PATCH", "/api/v1/records/"+id, doc, `{"version":1,"sections":{"pl":"Rest","ex":null}}`)
	m = decode(t, rec)
	sec := m["sections"].(map[string]any)
	if rec.Code != 200 || m["version"] != float64(2) || sec["pl"] != "Rest" || sec["cc"] != "Cough" || sec["ex"] != nil {
		t.Fatalf("patch: %d %v", rec.Code, m)
	}
	rec = e.do("PATCH", "/api/v1/records/"+id, doc, `{"version":1,"sections":{"pl":"x"}}`)
	c, d = errOf(t, rec)
	if rec.Code != 409 || c != "version_conflict" || d["current_version"] != "2" {
		t.Errorf("version_conflict: %d %s %v", rec.Code, c, d)
	}
	rec = e.do("PATCH", "/api/v1/records/"+id, doc2, `{"version":2,"sections":{"pl":"x"}}`)
	if c, _ = errOf(t, rec); rec.Code != 403 || c != "not_record_author" {
		t.Errorf("not author: %d %s", rec.Code, c)
	}
	if rec := e.do("PATCH", "/api/v1/records/"+id, doc, `{"version":2,"sections":{"zz":"x"}}`); rec.Code != 422 {
		t.Errorf("unknown section: %d", rec.Code)
	}

	// addendum before signing
	rec = e.do("POST", "/api/v1/records/"+id+"/addenda", doc, `{"text":"later"}`)
	if c, _ = errOf(t, rec); rec.Code != 409 || c != "record_not_signed" {
		t.Errorf("addendum on draft: %d %s", rec.Code, c)
	}

	// sign: other author, stale, then signed (visit completed through the fake)
	if rec := e.do("POST", "/api/v1/records/"+id+"/sign", doc2, `{"version":2}`); rec.Code != 403 {
		t.Errorf("sign by other: %d", rec.Code)
	}
	if rec := e.do("POST", "/api/v1/records/"+id+"/sign", doc, `{"version":1}`); rec.Code != 409 {
		t.Errorf("sign stale: %d", rec.Code)
	}
	rec = e.do("POST", "/api/v1/records/"+id+"/sign", doc, `{"version":2}`)
	m = decode(t, rec)
	if rec.Code != 200 || m["status"] != "signed" || m["signed_at"] == nil || m["signed_by"].(map[string]any)["full_name"] != "dr. Anindya" || m["version"] != float64(3) {
		t.Fatalf("sign: %d %v", rec.Code, m)
	}
	if v, _ := e.visits.Visit(t.Context(), facA, visKen); v.Status != "done" {
		t.Errorf("visit status %q, want done", v.Status)
	}
	if rec := e.do("POST", "/api/v1/records/"+id+"/sign", doc, `{"version":2}`); rec.Code != 200 {
		t.Errorf("repeat sign: %d", rec.Code)
	}

	// signed is immutable; addendum works
	rec = e.do("PATCH", "/api/v1/records/"+id, doc, `{"version":3,"sections":{"pl":"changed"}}`)
	if c, _ = errOf(t, rec); rec.Code != 409 || c != "record_signed" {
		t.Errorf("patch signed: %d %s", rec.Code, c)
	}
	rec = e.do("POST", "/api/v1/records/"+id+"/addenda", doc2, `{"text":"Parent called: no reaction after 24 hours."}`)
	m = decode(t, rec)
	if rec.Code != 201 || m["text"] == "" || m["added_by"].(map[string]any)["full_name"] != "dr. Budi" || m["id"] == nil || m["created_at"] == nil {
		t.Fatalf("addendum: %d %v", rec.Code, m)
	}
	if rec := e.do("POST", "/api/v1/records/"+id+"/addenda", doc, `{"text":""}`); rec.Code != 422 {
		t.Errorf("empty addendum: %d", rec.Code)
	}
	m = decode(t, e.do("GET", "/api/v1/records/"+id, doc, ""))
	if len(m["addenda"].([]any)) != 1 || m["sections"].(map[string]any)["pl"] != "Rest" {
		t.Errorf("get after addendum: %v", m)
	}

	// list, draft-count, chart summary
	rec = e.do("GET", base+"/records?status=signed", doc, "")
	m = decode(t, rec)
	rows := m["data"].([]any)
	if rec.Code != 200 || len(rows) != 1 || m["next_cursor"] != nil {
		t.Fatalf("list: %d %v", rec.Code, m)
	}
	row := rows[0].(map[string]any)
	if row["id"] != id || row["date"] != "2026-12-01" || row["status"] != "signed" || row["title"] != "Cough" || row["subtitle"] != "dr. Anindya" ||
		row["primary_diagnosis"] != nil || row["doctor"].(map[string]any)["full_name"] != "dr. Anindya" {
		t.Errorf("list row: %v", row)
	}
	for _, q := range []string{"?limit=0", "?limit=x", "?status=open", "?from=soon", "?cursor=!!"} {
		if rec := e.do("GET", base+"/records"+q, doc, ""); rec.Code != 422 {
			t.Errorf("list %s: %d", q, rec.Code)
		}
	}
	e.do("POST", base+"/records", doc, `{"sections":{"cc":"draft one"}}`)
	m = decode(t, e.do("GET", "/api/v1/records/draft-count", doc, ""))
	if m["drafts"] != float64(1) || m["older_than_today"] != float64(0) {
		t.Errorf("draft count: %v", m)
	}

	rec = e.do("GET", base+"/chart-summary", doc, "")
	m = decode(t, rec)
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("chart: %d %s", rec.Code, rec.Body)
	}
	for _, k := range []string{"patient", "alerts", "open_visit", "latest_vitals", "active_diagnoses", "current_medicines", "recent_visits", "recent_lab_results", "pending_lab_results", "immunizations"} {
		if _, ok := m[k]; !ok {
			t.Errorf("chart-summary lacks %q: %v", k, m)
		}
	}
	if m["immunizations"] != nil || m["pending_lab_results"] != float64(0) || len(m["current_medicines"].([]any)) != 0 || len(m["recent_visits"].([]any)) != 2 {
		t.Errorf("chart parts: %v", m)
	}

	// roles: nurse and no token on every endpoint; a doctor of facility B sees none of facility A's data
	type call struct{ method, path, body string }
	calls := []call{
		{"POST", base + "/records", `{}`}, {"GET", base + "/records", ""}, {"GET", base + "/chart-summary", ""},
		{"GET", "/api/v1/records/draft-count", ""}, {"GET", "/api/v1/records/" + id, ""},
		{"PATCH", "/api/v1/records/" + id, `{"version":3,"sections":{"pl":"x"}}`}, {"POST", "/api/v1/records/" + id + "/sign", `{"version":3}`},
		{"POST", "/api/v1/records/" + id + "/addenda", `{"text":"x"}`},
	}
	for _, c := range calls {
		if got := e.do(c.method, c.path, nurse, c.body).Code; got != 403 {
			t.Errorf("nurse %s %s: %d, want 403", c.method, c.path, got)
		}
		if got := e.do(c.method, c.path, "", c.body).Code; got != 401 {
			t.Errorf("no token %s %s: %d, want 401", c.method, c.path, got)
		}
		if strings.Contains(c.path, "draft-count") {
			continue
		}
		if got := e.do(c.method, c.path, docB, c.body).Code; got != 404 {
			t.Errorf("facility B %s %s: %d, want 404", c.method, c.path, got)
		}
	}
	if m := decode(t, e.do("GET", "/api/v1/records/draft-count", docB, "")); m["drafts"] != float64(0) {
		t.Errorf("draft count leaks: %v", m)
	}
}

func TestNoteRolesBeyondNurse(t *testing.T) {
	e := newEnv(t)
	doc := e.login(t, "dok@a.test", facA, "doctor", "dr. Anindya")
	rec := e.do("POST", "/api/v1/patients/"+patKen+"/records", doc, `{"specialty":"pediatrics","sections":{"s":"a"}}`)
	id := decode(t, rec)["id"].(string)
	for _, role := range []string{"staff", "admin", "pharmacist", "finance"} {
		tok := e.login(t, role+"@a.test", facA, role, role)
		for _, c := range []struct{ method, path, body string }{
			{"POST", "/api/v1/patients/" + patKen + "/records", `{}`}, {"GET", "/api/v1/patients/" + patKen + "/records", ""},
			{"GET", "/api/v1/patients/" + patKen + "/chart-summary", ""}, {"GET", "/api/v1/records/draft-count", ""},
			{"GET", "/api/v1/records/" + id, ""}, {"PATCH", "/api/v1/records/" + id, `{"version":1,"sections":{"s":"x"}}`},
			{"POST", "/api/v1/records/" + id + "/sign", `{"version":1}`}, {"POST", "/api/v1/records/" + id + "/addenda", `{"text":"x"}`},
		} {
			if got := e.do(c.method, c.path, tok, c.body).Code; got != 403 {
				t.Errorf("%s %s %s: %d, want 403", role, c.method, c.path, got)
			}
		}
	}
}
