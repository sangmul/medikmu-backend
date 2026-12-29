package recordshttp_test

import (
	"strings"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/records/recordstest"
)

// upload registers a ready PNG uploaded by the user behind token.
func (e *env) upload(t *testing.T, id, token string) string {
	t.Helper()
	p, err := e.auth.VerifyAccessToken(token)
	if err != nil {
		t.Fatal(err)
	}
	e.files.Add(recordstest.FakeFile{ID: id, Owner: p.UserID, Purpose: "sketch", ContentType: "image/png", SizeBytes: 100_000})
	return id
}

func sketchBody(file string, extra string) string {
	return `{"template_id":"face-front","title":"Sketch: Face, front","image_file_id":"` + file + `","width":920,"height":690,` + extra +
		`"pins":[{"n":1,"x":412,"y":188,"color":"#c8451f","title":"Papules","note":"Papules, 14"},{"n":2,"x":300,"y":300,"color":"#1f4e80","title":"Right cheek","note":"Pustules, 9"}]}`
}

func TestSketchEndpoints(t *testing.T) {
	e := newEnv(t)
	doc := e.login(t, "dok@a.test", facA, "doctor", "dr. Anindya")
	doc2 := e.login(t, "dok2@a.test", facA, "doctor", "dr. Budi")
	nurse := e.login(t, "dewi@a.test", facA, "nurse", "Nurse Dewi")
	admin := e.login(t, "adm@a.test", facA, "admin", "Admin")
	docB := e.login(t, "dokb@b.test", facB, "doctor", "dr. Bob")
	adminB := e.login(t, "admb@b.test", facB, "admin", "Admin B")
	base := "/api/v1/patients/" + patKen
	file := func(n int, token string) string {
		return e.upload(t, "f0000000-0000-4000-8000-00000000000"+string(rune('0'+n)), token)
	}

	rec := e.do("POST", base+"/records", doc, `{"visit_id":"`+visKen+`","sections":{"cc":"Rash"}}`)
	if rec.Code != 201 {
		t.Fatalf("record: %d %s", rec.Code, rec.Body)
	}
	recordID := decode(t, rec)["id"].(string)

	// create
	f1 := file(1, doc)
	rec = e.do("POST", base+"/sketches", doc, sketchBody(f1, `"visit_id":"`+visKen+`","record_id":"`+recordID+`",`))
	if rec.Code != 201 || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	m := decode(t, rec)
	id := m["id"].(string)
	by := m["created_by"].(map[string]any)
	if rec.Header().Get("Location") != "/api/v1/sketches/"+id || m["patient_id"] != patKen || m["visit_id"] != visKen || m["record_id"] != recordID ||
		m["template_id"] != "face-front" || m["title"] != "Sketch: Face, front" || m["pin_count"] != float64(2) || len(m["pins"].([]any)) != 2 ||
		!strings.Contains(m["image_url"].(string), f1) || m["image_url_expires_at"] == "" || by["full_name"] != "dr. Anindya" || m["width"] != float64(920) {
		t.Fatalf("create body: %v", m)
	}
	pin := m["pins"].([]any)[0].(map[string]any)
	if pin["n"] != float64(1) || pin["x"] != float64(412) || pin["color"] != "#c8451f" || pin["note"] != "Papules, 14" {
		t.Errorf("pin: %v", pin)
	}

	// errors of create
	cases := []struct {
		name   string
		token  string
		path   string
		body   string
		status int
		code   string
		field  string
	}{
		{"unknown template", doc, base, strings.Replace(sketchBody(file(2, doc), ""), "face-front", "face", 1), 422, "invalid_request", "template_id"},
		{"too many pins", doc, base, `{"template_id":"blank","title":"t","image_file_id":"` + file(3, doc) + `","width":920,"height":690,"pins":[` +
			strings.TrimSuffix(strings.Repeat(`{"n":1,"x":1,"y":1,"color":"#000000"},`, 51), ",") + `]}`, 422, "invalid_request", "pins"},
		{"image used twice", doc, base, sketchBody(f1, ""), 422, "invalid_request", "image_file_id"},
		{"image of someone else", doc, base, sketchBody(file(4, doc2), ""), 422, "invalid_request", "image_file_id"},
		{"no image", doc, base, `{"template_id":"blank","title":"t","width":9,"height":9}`, 422, "invalid_request", "image_file_id"},
		{"malformed json", doc, base, `{"pins":"x"}`, 400, "invalid_request", ""},
		{"nurse", nurse, base, sketchBody(file(5, nurse), ""), 403, "forbidden", ""},
		{"admin", admin, base, sketchBody(file(6, admin), ""), 403, "forbidden", ""},
		{"patient of another facility", docB, base, sketchBody(file(7, docB), ""), 404, "not_found", ""},
		{"visit of another facility", doc, base, sketchBody(file(8, doc), `"visit_id":"`+visBob+`",`), 404, "not_found", ""},
	}
	for _, c := range cases {
		rec := e.do("POST", c.path+"/sketches", c.token, c.body)
		code, details := errOf(t, rec)
		if rec.Code != c.status || code != c.code || (c.field != "" && details[c.field] == nil) {
			t.Errorf("%s: %d %s %v", c.name, rec.Code, code, details)
		}
	}
	if rec := e.do("POST", base+"/sketches", "", sketchBody(f1, "")); rec.Code != 401 {
		t.Errorf("no token: %d", rec.Code)
	}

	// signed record: 409 record_signed, but a draft sketch (no record) is fine
	if rec := e.do("POST", "/api/v1/records/"+recordID+"/sign", doc, `{"version":1,"complete_visit":false}`); rec.Code != 200 {
		t.Fatalf("sign: %d %s", rec.Code, rec.Body)
	}
	rec = e.do("POST", base+"/sketches", doc, sketchBody(file(9, doc), `"record_id":"`+recordID+`",`))
	if c, _ := errOf(t, rec); rec.Code != 409 || c != "record_signed" {
		t.Errorf("signed record: %d %s", rec.Code, c)
	}
	rec = e.do("POST", base+"/sketches", doc, sketchBody(e.upload(t, "f0000000-0000-4000-8000-0000000000a0", doc), ""))
	if rec.Code != 201 || decode(t, rec)["record_id"] != nil || decode(t, rec)["visit_id"] != nil {
		t.Fatalf("draft sketch: %d %s", rec.Code, rec.Body)
	}

	// list, compare, get
	rec = e.do("GET", base+"/sketches?template_id=face-front&limit=2", doc2, "")
	m = decode(t, rec)
	data := m["data"].([]any)
	if rec.Code != 200 || len(data) != 2 || m["next_cursor"] != nil || rec.Header().Get("Cache-Control") != "no-store" || data[0].(map[string]any)["image_url"] == "" {
		t.Fatalf("list: %d %s", rec.Code, rec.Body)
	}
	if rec := e.do("GET", base+"/sketches?visit_id="+visKen, doc, ""); len(decode(t, rec)["data"].([]any)) != 1 {
		t.Errorf("by visit: %s", rec.Body)
	}
	if rec := e.do("GET", base+"/sketches?limit=1", doc, ""); decode(t, rec)["next_cursor"] == nil {
		t.Errorf("paging: %s", rec.Body)
	}
	for _, q := range []string{"?limit=0", "?limit=abc", "?limit=101", "?cursor=zzz", "?template_id=nope", "?visit_id=x"} {
		if rec := e.do("GET", base+"/sketches"+q, doc, ""); rec.Code != 422 {
			t.Errorf("%s: %d", q, rec.Code)
		}
	}
	if rec := e.do("GET", base+"/sketches", nurse, ""); rec.Code != 403 {
		t.Errorf("nurse list: %d", rec.Code)
	}
	if rec := e.do("GET", base+"/sketches", docB, ""); rec.Code != 404 {
		t.Errorf("other facility list: %d", rec.Code)
	}
	rec = e.do("GET", "/api/v1/sketches/"+id, doc2, "")
	if m = decode(t, rec); rec.Code != 200 || m["id"] != id || m["image_url"] == "" {
		t.Fatalf("get: %d %s", rec.Code, rec.Body)
	}
	for name, c := range map[string]struct {
		token string
		code  int
	}{"nurse": {nurse, 403}, "admin": {admin, 403}, "other facility": {docB, 404}} {
		if rec := e.do("GET", "/api/v1/sketches/"+id, c.token, ""); rec.Code != c.code {
			t.Errorf("get as %s: %d", name, rec.Code)
		}
	}
	if rec := e.do("GET", "/api/v1/sketches/nope", doc, ""); rec.Code != 404 {
		t.Errorf("bad id: %d", rec.Code)
	}

	// delete
	if rec := e.do("DELETE", "/api/v1/sketches/"+id, doc2, ""); rec.Code != 403 {
		t.Errorf("another doctor: %d", rec.Code)
	}
	if rec := e.do("DELETE", "/api/v1/sketches/"+id, nurse, ""); rec.Code != 403 {
		t.Errorf("nurse: %d", rec.Code)
	}
	if rec := e.do("DELETE", "/api/v1/sketches/"+id, adminB, ""); rec.Code != 404 {
		t.Errorf("admin of another facility: %d", rec.Code)
	}
	if rec := e.do("DELETE", "/api/v1/sketches/"+id, doc, ""); rec.Code != 204 || rec.Body.Len() != 0 {
		t.Errorf("creator: %d %s", rec.Code, rec.Body)
	}
	if rec := e.do("DELETE", "/api/v1/sketches/"+id, doc, ""); rec.Code != 404 {
		t.Errorf("twice: %d", rec.Code)
	}
	if rec := e.do("GET", "/api/v1/sketches/"+id, doc, ""); rec.Code != 404 {
		t.Errorf("get removed: %d", rec.Code)
	}
	other := decode(t, e.do("GET", base+"/sketches", doc, ""))["data"].([]any)[0].(map[string]any)["id"].(string)
	if rec := e.do("DELETE", "/api/v1/sketches/"+other, admin, ""); rec.Code != 204 {
		t.Errorf("admin removes: %d", rec.Code)
	}

	got := strings.Join(e.audit.Actions(), " ")
	for _, a := range []string{"sketch.create", "sketch.read", "sketch.remove"} {
		if !strings.Contains(got, a) {
			t.Errorf("no %s audit row in %s", a, got)
		}
	}
}

func TestOdontogramEndpoints(t *testing.T) {
	e := newEnv(t)
	doc := e.login(t, "dok@a.test", facA, "doctor", "drg. Maya Sari")
	doc2 := e.login(t, "dok2@a.test", facA, "doctor", "drg. Budi")
	nurse := e.login(t, "dewi@a.test", facA, "nurse", "Nurse Dewi")
	admin := e.login(t, "adm@a.test", facA, "admin", "Admin")
	docB := e.login(t, "dokb@b.test", facB, "doctor", "drg. Bob")
	url := "/api/v1/patients/" + patKen + "/odontogram"

	rec := e.do("GET", url, doc, "")
	m := decode(t, rec)
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" || m["revision"] != float64(0) || len(m["teeth"].(map[string]any)) != 0 ||
		m["updated_at"] != nil || m["updated_by"] != nil || m["patient_id"] != patKen {
		t.Fatalf("empty: %d %s", rec.Code, rec.Body)
	}

	put := `{"base_revision":0,"visit_id":"` + visKen + `","teeth":{"18":{"condition":"missing","note":"Extracted 2019"},"24":{"condition":"cavity","note":"Dentin caries."},"26":{"condition":"healthy"}}}`
	rec = e.do("PUT", url, doc, put)
	m = decode(t, rec)
	teeth := m["teeth"].(map[string]any)
	if rec.Code != 200 || m["revision"] != float64(1) || len(teeth) != 2 || teeth["18"].(map[string]any)["note"] != "Extracted 2019" ||
		m["updated_by"].(map[string]any)["full_name"] != "drg. Maya Sari" || m["updated_at"] == nil {
		t.Fatalf("put: %d %s", rec.Code, rec.Body)
	}

	// 409: stale base, details carry the current revision; the loser's data is not stored
	rec = e.do("PUT", url, doc2, `{"base_revision":0,"teeth":{"38":{"condition":"planned"}}}`)
	if c, d := errOf(t, rec); rec.Code != 409 || c != "revision_conflict" || d["current_revision"] != "1" {
		t.Errorf("conflict: %d %s %v", rec.Code, c, d)
	}
	if m = decode(t, e.do("GET", url, doc2, "")); len(m["teeth"].(map[string]any)) != 2 {
		t.Errorf("lost save stored: %v", m)
	}

	// 422 with every failing field
	rec = e.do("PUT", url, doc, `{"base_revision":1,"teeth":{"19":{"condition":"cavity"},"24":{"condition":"rotten"},"25":{"condition":"cavity","note":"`+strings.Repeat("a", 201)+`"}}}`)
	_, d := errOf(t, rec)
	if rec.Code != 422 || d["teeth.19"] != "not a valid FDI tooth number" || d["teeth.24.condition"] != "unknown condition" || d["teeth.25.note"] == nil {
		t.Errorf("validation: %d %v", rec.Code, d)
	}
	if rec := e.do("PUT", url, doc, `{"teeth":{}}`); rec.Code != 422 {
		t.Errorf("missing base_revision: %d", rec.Code)
	}
	if rec := e.do("PUT", url, doc, `{"base_revision":"x"}`); rec.Code != 400 {
		t.Errorf("malformed: %d", rec.Code)
	}
	if rec := e.do("PUT", url, doc, `{"base_revision":1,"visit_id":"`+visBob+`","teeth":{}}`); rec.Code != 404 {
		t.Errorf("visit of another facility: %d", rec.Code)
	}

	// second save and the history
	if rec := e.do("PUT", url, doc, `{"base_revision":1,"teeth":{"18":{"condition":"missing","note":"Extracted 2019"},"24":{"condition":"filling"}}}`); rec.Code != 200 {
		t.Fatalf("second put: %d %s", rec.Code, rec.Body)
	}
	rec = e.do("GET", url+"/revisions", doc2, "")
	m = decode(t, rec)
	data := m["data"].([]any)
	if rec.Code != 200 || len(data) != 2 || m["next_cursor"] != nil {
		t.Fatalf("revisions: %d %s", rec.Code, rec.Body)
	}
	r2, r1 := data[0].(map[string]any), data[1].(map[string]any)
	if r2["revision"] != float64(2) || r2["visit_id"] != nil || len(r2["changed_teeth"].([]any)) != 1 || r2["changed_teeth"].([]any)[0] != "24" ||
		r1["revision"] != float64(1) || r1["visit_id"] != visKen || len(r1["changed_teeth"].([]any)) != 2 || r1["saved_by"].(map[string]any)["full_name"] != "drg. Maya Sari" {
		t.Errorf("revision rows: %v", data)
	}
	if m = decode(t, e.do("GET", url+"/revisions?limit=1", doc, "")); len(m["data"].([]any)) != 1 || m["next_cursor"] == nil {
		t.Errorf("paging: %v", m)
	}
	for _, q := range []string{"?limit=0", "?limit=101", "?cursor=zzz"} {
		if rec := e.do("GET", url+"/revisions"+q, doc, ""); rec.Code != 422 {
			t.Errorf("%s: %d", q, rec.Code)
		}
	}

	// only doctors, only their own facility
	for name, token := range map[string]string{"nurse": nurse, "admin": admin} {
		for _, call := range [][3]string{{"GET", url, ""}, {"PUT", url, `{"base_revision":2}`}, {"GET", url + "/revisions", ""}} {
			if rec := e.do(call[0], call[1], token, call[2]); rec.Code != 403 {
				t.Errorf("%s %s %s: %d", name, call[0], call[1], rec.Code)
			}
		}
	}
	for _, call := range [][3]string{{"GET", url, ""}, {"PUT", url, `{"base_revision":0}`}, {"GET", url + "/revisions", ""}} {
		if rec := e.do(call[0], call[1], docB, call[2]); rec.Code != 404 {
			t.Errorf("other facility %s %s: %d", call[0], call[1], rec.Code)
		}
	}
	if rec := e.do("GET", url, "", ""); rec.Code != 401 {
		t.Errorf("no token: %d", rec.Code)
	}

	got := strings.Join(e.audit.Actions(), " ")
	for _, a := range []string{"odontogram.update", "odontogram.read"} {
		if !strings.Contains(got, a) {
			t.Errorf("no %s audit row in %s", a, got)
		}
	}
}
