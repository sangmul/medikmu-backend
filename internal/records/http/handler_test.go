package recordshttp_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/auth/authtest"
	authservice "github.com/sangmul/medikmu-backend/internal/auth/service"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/records/domain"
	recordshttp "github.com/sangmul/medikmu-backend/internal/records/http"
	"github.com/sangmul/medikmu-backend/internal/records/recordstest"
	"github.com/sangmul/medikmu-backend/internal/records/service"
)

const (
	facA    = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	facB    = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	patKen  = "c0000000-0000-4000-8000-00000000000c"
	patBob  = "c0000000-0000-4000-8000-0000000000bb"
	visKen  = "d0000000-0000-4000-8000-00000000000d"
	visDone = "d0000000-0000-4000-8000-0000000000dd"
	visBob  = "d0000000-0000-4000-8000-0000000000bb"
)

type env struct {
	srv       http.Handler
	authStore *authtest.MemStore
	auth      *authservice.Service
	store     *recordstest.Store
	audit     *audit.Memory
	visits    *recordstest.Visits
	files     *recordstest.Files
	labs      *recordstest.Labs
}

func newEnv(t *testing.T) *env {
	t.Helper()
	as := authtest.NewMemStore()
	auth, err := authservice.New(as, authservice.Config{JWTSecret: []byte("test-secret-test-secret-test-secret-123"), AccessTTL: time.Hour, RefreshTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	st := recordstest.NewStore(
		domain.Icd10{Code: "J06.9", Name: "Acute upper respiratory infection, unspecified", NameID: "Infeksi saluran napas atas akut, tidak spesifik", Group: "Diseases of the respiratory system"},
		domain.Icd10{Code: "J06.0", Name: "Acute laryngopharyngitis", NameID: "Laringofaringitis akut", Group: "Diseases of the respiratory system"},
	)
	visits, patients := recordstest.NewVisits(), recordstest.NewPatients()
	patients.Add(facA, patKen)
	patients.Add(facB, patBob)
	visits.Add(facA, domain.VisitRef{ID: visKen, PatientID: patKen, Status: "in_room", Date: "2026-12-01"})
	visits.Add(facA, domain.VisitRef{ID: visDone, PatientID: patKen, Status: "done", Date: "2026-11-01"})
	visits.Add(facB, domain.VisitRef{ID: visBob, PatientID: patBob, Status: "in_room", Date: "2026-12-01"})
	au := &audit.Memory{}
	files := recordstest.NewFiles()
	labs := &recordstest.Labs{}
	svc := service.New(st, au, visits, patients, service.WithDoctors(recordstest.NewDoctors()), service.WithSketchFiles(files), service.WithEcgFiles(files), service.WithLabSeries(labs), service.WithClock(func() time.Time { return time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC) }))
	h := recordshttp.New(svc, auth.VerifyAccessToken)
	return &env{srv: httpx.NewRouter(config.Config{}, h.Mount), authStore: as, auth: auth, store: st, audit: au, visits: visits, files: files, labs: labs}
}

func (e *env) login(t *testing.T, email, facility, role, name string) string {
	t.Helper()
	pair, err := e.auth.Register(t.Context(), authservice.RegisterInput{Email: email, Password: "correct-horse", FullName: name})
	if err != nil {
		t.Fatal(err)
	}
	p, _ := e.auth.VerifyAccessToken(pair.AccessToken)
	e.authStore.AddMembership(p.UserID, facility, role)
	e.store.AddUser(p.UserID, name)
	pair, err = e.auth.SwitchFacility(t.Context(), p.UserID, pair.RefreshToken, facility)
	if err != nil {
		t.Fatal(err)
	}
	return pair.AccessToken
}

func (e *env) do(method, path, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	return rec
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if rec.Body.Len() == 0 {
		return nil
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return m
}

func errOf(t *testing.T, rec *httptest.ResponseRecorder) (string, map[string]any) {
	t.Helper()
	er, _ := decode(t, rec)["error"].(map[string]any)
	code, _ := er["code"].(string)
	details, _ := er["details"].(map[string]any)
	return code, details
}

func TestVitalsEndpoints(t *testing.T) {
	e := newEnv(t)
	nurse := e.login(t, "dewi@a.test", facA, "nurse", "Nurse Dewi")
	doc := e.login(t, "dok@a.test", facA, "doctor", "dr. Anindya")
	front := e.login(t, "rina@a.test", facA, "staff", "Rina")
	admin := e.login(t, "adm@a.test", facA, "admin", "Admin")
	adminB := e.login(t, "admb@b.test", facB, "admin", "Admin B")
	nurseB := e.login(t, "nb@b.test", facB, "nurse", "Nurse B")

	full := `{"weight_kg":11.8,"height_cm":86,"temp_c":38.4,"hr_bpm":112,"spo2_pct":93,"bp_sys":135,"bp_dia":85}`
	rec := e.do("PUT", "/api/v1/visits/"+visKen+"/vitals", nurse, full)
	if rec.Code != 201 || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("first save: %d %s %v", rec.Code, rec.Body, rec.Header())
	}
	m := decode(t, rec)
	flags := m["flags"].(map[string]any)
	by := m["measured_by"].(map[string]any)
	if m["visit_id"] != visKen || m["patient_id"] != patKen || m["date"] != "2026-12-01" || m["weight_kg"] != 11.8 || m["hr_bpm"] != float64(112) ||
		flags["bp"] != "watch" || flags["temp"] != "high" || flags["spo2"] != "watch" || by["full_name"] != "Nurse Dewi" || m["measured_at"] == nil {
		t.Fatalf("body: %v", m)
	}

	rec = e.do("PUT", "/api/v1/visits/"+visKen+"/vitals", doc, `{"weight_kg":12}`)
	m = decode(t, rec)
	if rec.Code != 200 || m["height_cm"] != nil || m["bp_sys"] != nil || m["measured_by"].(map[string]any)["full_name"] != "dr. Anindya" ||
		m["flags"].(map[string]any)["bp"] != nil {
		t.Fatalf("replace: %d %v", rec.Code, m)
	}

	// Roles and tenant isolation.
	for name, tc := range map[string]struct {
		token, path string
		want        int
	}{
		"front desk put":        {front, "/api/v1/visits/" + visKen + "/vitals", 403},
		"admin put":             {admin, "/api/v1/visits/" + visKen + "/vitals", 403},
		"no token":              {"", "/api/v1/visits/" + visKen + "/vitals", 401},
		"facility B visit":      {nurseB, "/api/v1/visits/" + visKen + "/vitals", 404},
		"done visit":            {nurse, "/api/v1/visits/" + visDone + "/vitals", 409},
		"unknown visit":         {nurse, "/api/v1/visits/d0000000-0000-4000-8000-000000000999/vitals", 404},
		"not a uuid":            {nurse, "/api/v1/visits/nope/vitals", 404},
		"own facility visit, B": {nurseB, "/api/v1/visits/" + visBob + "/vitals", 201},
	} {
		if got := e.do("PUT", tc.path, tc.token, `{"weight_kg":12}`).Code; got != tc.want {
			t.Errorf("%s: %d, want %d", name, got, tc.want)
		}
	}
	if code, _ := errOf(t, e.do("PUT", "/api/v1/visits/"+visDone+"/vitals", nurse, `{"weight_kg":12}`)); code != "visit_closed" {
		t.Errorf("code: %s", code)
	}

	// Validation: details keyed by field.
	rec = e.do("PUT", "/api/v1/visits/"+visKen+"/vitals", nurse, `{"weight_kg":0,"bp_sys":80,"bp_dia":90}`)
	code, details := errOf(t, rec)
	if rec.Code != 422 || code != "invalid_request" || details["weight_kg"] != "Weight should be 1 to 250 kg." || details["bp_sys"] != "Systolic must be higher than diastolic." {
		t.Fatalf("validation: %d %s %v", rec.Code, code, details)
	}
	if rec := e.do("PUT", "/api/v1/visits/"+visKen+"/vitals", nurse, `{"weight_kg":"heavy"}`); rec.Code != 400 {
		t.Errorf("malformed: %d", rec.Code)
	}

	// Reads.
	for _, tok := range []string{nurse, doc, admin} {
		if rec := e.do("GET", "/api/v1/visits/"+visKen+"/vitals", tok, ""); rec.Code != 200 || decode(t, rec)["weight_kg"] != 12.0 {
			t.Errorf("get: %d %s", rec.Code, rec.Body)
		}
	}
	if rec := e.do("GET", "/api/v1/visits/"+visKen+"/vitals", front, ""); rec.Code != 403 {
		t.Errorf("front desk get: %d", rec.Code)
	}
	if rec := e.do("GET", "/api/v1/visits/"+visKen+"/vitals", adminB, ""); rec.Code != 404 {
		t.Errorf("facility B get: %d", rec.Code)
	}
	if rec := e.do("GET", "/api/v1/visits/"+visDone+"/vitals", nurse, ""); rec.Code != 404 {
		t.Errorf("none recorded: %d", rec.Code)
	}

	// History.
	rec = e.do("GET", "/api/v1/patients/"+patKen+"/vitals?limit=1", doc, "")
	m = decode(t, rec)
	if rec.Code != 200 || len(m["data"].([]any)) != 1 || m["next_cursor"] != nil {
		t.Fatalf("history: %d %v", rec.Code, m)
	}
	if rec := e.do("GET", "/api/v1/patients/"+patKen+"/vitals", admin, ""); rec.Code != 403 {
		t.Errorf("admin history: %d", rec.Code)
	}
	if rec := e.do("GET", "/api/v1/patients/"+patKen+"/vitals", nurseB, ""); rec.Code != 404 {
		t.Errorf("facility B history: %d", rec.Code)
	}
	for _, q := range []string{"?limit=abc", "?limit=0", "?limit=201", "?cursor=!!", "?from=yesterday"} {
		if rec := e.do("GET", "/api/v1/patients/"+patKen+"/vitals"+q, doc, ""); rec.Code != 422 {
			t.Errorf("%s: %d", q, rec.Code)
		}
	}

	var actions []string
	for _, en := range e.audit.Entries {
		actions = append(actions, en.Action)
	}
	if !strings.Contains(strings.Join(actions, ","), "vitals.write,vitals.write") || !strings.Contains(strings.Join(actions, ","), "vitals.read") {
		t.Errorf("audit: %v", actions)
	}
}

func TestVitalsHistoryCursor(t *testing.T) {
	e := newEnv(t)
	nurse := e.login(t, "dewi@a.test", facA, "nurse", "Nurse Dewi")
	// Two visits' vitals: the one saved later is first.
	for _, v := range []string{visDone, visKen} {
		e.store.VisitDates[v] = "2026-12-01"
	}
	// visDone is closed, so write its set through the store directly.
	if _, _, err := e.store.SaveVitals(t.Context(), facA, visDone, patKen, "", domain.Vitals{WeightKg: 10}, time.Date(2026, 11, 1, 3, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	if rec := e.do("PUT", "/api/v1/visits/"+visKen+"/vitals", nurse, `{"weight_kg":11}`); rec.Code != 201 {
		t.Fatalf("%d", rec.Code)
	}
	rec := e.do("GET", "/api/v1/patients/"+patKen+"/vitals?limit=1", nurse, "")
	m := decode(t, rec)
	cursor, _ := m["next_cursor"].(string)
	first := m["data"].([]any)[0].(map[string]any)
	if cursor == "" || first["visit_id"] != visKen {
		t.Fatalf("page 1: %v", m)
	}
	rec = e.do("GET", "/api/v1/patients/"+patKen+"/vitals?limit=1&cursor="+cursor, nurse, "")
	m = decode(t, rec)
	if second := m["data"].([]any)[0].(map[string]any); second["visit_id"] != visDone || m["next_cursor"] != nil {
		t.Fatalf("page 2: %v", m)
	}
}

func TestIcd10Endpoints(t *testing.T) {
	e := newEnv(t)
	front := e.login(t, "rina@a.test", facA, "staff", "Rina")

	rec := e.do("GET", "/api/v1/icd10?q=J06", front, "")
	m := decode(t, rec)
	data := m["data"].([]any)
	if rec.Code != 200 || len(data) != 2 || data[0].(map[string]any)["code"] != "J06.0" || data[0].(map[string]any)["name_id"] != "Laringofaringitis akut" ||
		data[0].(map[string]any)["group"] != "Diseases of the respiratory system" {
		t.Fatalf("search: %d %v", rec.Code, m)
	}
	rec = e.do("GET", "/api/v1/icd10?q=laringo&lang=id&limit=1", front, "")
	if data := decode(t, rec)["data"].([]any); rec.Code != 200 || len(data) != 1 {
		t.Fatalf("lang id: %d %s", rec.Code, rec.Body)
	}
	for _, q := range []string{"", "?q=a", "?q=fever&limit=51", "?q=fever&lang=fr", "?q=fever&limit=x"} {
		if rec := e.do("GET", "/api/v1/icd10"+q, front, ""); rec.Code != 422 {
			t.Errorf("%q: %d", q, rec.Code)
		}
	}
	if rec := e.do("GET", "/api/v1/icd10?q=fever", "", ""); rec.Code != 401 {
		t.Errorf("no token: %d", rec.Code)
	}
	for path, want := range map[string]int{"/api/v1/icd10/J06.9": 200, "/api/v1/icd10/j069": 200, "/api/v1/icd10/Z99.9": 404, "/api/v1/icd10/nope": 404} {
		if rec := e.do("GET", path, front, ""); rec.Code != want {
			t.Errorf("%s: %d", path, rec.Code)
		}
	}
}

func TestDiagnosisEndpoints(t *testing.T) {
	e := newEnv(t)
	doc := e.login(t, "dok@a.test", facA, "doctor", "dr. Anindya Prameswari, Sp.A")
	nurse := e.login(t, "dewi@a.test", facA, "nurse", "Dewi")
	admin := e.login(t, "adm@a.test", facA, "admin", "Admin")
	docB := e.login(t, "dokb@b.test", facB, "doctor", "dr. B")

	create := `{"visit_id":"` + visKen + `","code":"J06.9","title":"Acute upper respiratory infection, unspecified","kind":"primary","status":"active","note":"Cough and runny nose for 3 days","since":"2026-12-01"}`
	rec := e.do("POST", "/api/v1/patients/"+patKen+"/diagnoses", doc, create)
	m := decode(t, rec)
	id, _ := m["id"].(string)
	if rec.Code != 201 || rec.Header().Get("Location") != "/api/v1/diagnoses/"+id || m["has_code"] != true || m["code"] != "J06.9" || m["resolved_on"] != nil ||
		m["visit_id"] != visKen || m["added_by"].(map[string]any)["full_name"] != "dr. Anindya Prameswari, Sp.A" || m["created_at"] == nil {
		t.Fatalf("create: %d %v", rec.Code, m)
	}
	if rec := e.do("POST", "/api/v1/patients/"+patKen+"/diagnoses", doc, create); rec.Code != 409 {
		t.Errorf("second primary: %d", rec.Code)
	} else if code, _ := errOf(t, rec); code != "primary_exists" {
		t.Errorf("code: %s", code)
	}
	rec = e.do("POST", "/api/v1/patients/"+patKen+"/diagnoses", doc, `{"title":"","code":"banana"}`)
	code, details := errOf(t, rec)
	if rec.Code != 422 || code != "invalid_request" || details["title"] != "required" || details["code"] != "not a valid ICD-10 code" {
		t.Fatalf("validation: %d %s %v", rec.Code, code, details)
	}
	rec = e.do("POST", "/api/v1/patients/"+patKen+"/diagnoses", doc, `{"title":"x","code":"Z99.9"}`)
	if code, _ := errOf(t, rec); rec.Code != 422 || code != "unknown_icd10" {
		t.Fatalf("unknown code: %d %s", rec.Code, code)
	}
	rec = e.do("POST", "/api/v1/patients/"+patKen+"/diagnoses", doc, `{"title":"Suspected allergy","status":"workup"}`)
	if m := decode(t, rec); rec.Code != 201 || m["has_code"] != false || m["code"] != "" {
		t.Fatalf("working diagnosis: %d %v", rec.Code, m)
	}
	for name, tc := range map[string]struct {
		token, patient string
		want           int
	}{
		"nurse":                 {nurse, patKen, 403},
		"admin":                 {admin, patKen, 403},
		"facility B doctor":     {docB, patKen, 404},
		"patient of facility B": {doc, patBob, 404},
	} {
		if got := e.do("POST", "/api/v1/patients/"+tc.patient+"/diagnoses", tc.token, `{"title":"x"}`).Code; got != tc.want {
			t.Errorf("create %s: %d, want %d", name, got, tc.want)
		}
	}

	// List: nurse and admin may read; hidden removed.
	for _, tok := range []string{doc, nurse, admin} {
		rec := e.do("GET", "/api/v1/patients/"+patKen+"/diagnoses", tok, "")
		if m := decode(t, rec); rec.Code != 200 || len(m["data"].([]any)) != 2 || m["next_cursor"] != nil {
			t.Errorf("list: %d %v", rec.Code, m)
		}
	}
	if rec := e.do("GET", "/api/v1/patients/"+patKen+"/diagnoses", docB, ""); rec.Code != 404 {
		t.Errorf("list facility B: %d", rec.Code)
	}
	for _, q := range []string{"?status=nope", "?limit=0", "?limit=101", "?visit_id=x", "?include_removed=maybe", "?cursor=zz"} {
		if rec := e.do("GET", "/api/v1/patients/"+patKen+"/diagnoses"+q, doc, ""); rec.Code != 422 {
			t.Errorf("%s: %d", q, rec.Code)
		}
	}

	// Patch.
	rec = e.do("PATCH", "/api/v1/diagnoses/"+id, doc, `{"status":"resolved","resolved_on":"2026-12-01","note":"Resolved after 5 days"}`)
	if m := decode(t, rec); rec.Code != 200 || m["status"] != "resolved" || m["resolved_on"] != "2026-12-01" || m["note"] != "Resolved after 5 days" {
		t.Fatalf("patch: %d %v", rec.Code, m)
	}
	for name, tc := range map[string]struct {
		token, body string
		want        int
	}{
		"nurse":      {nurse, `{"note":"x"}`, 403},
		"facility B": {docB, `{"note":"x"}`, 404},
		"empty":      {doc, `{}`, 422},
		"bad status": {doc, `{"status":"gone"}`, 422},
		"malformed":  {doc, `{`, 400},
	} {
		if got := e.do("PATCH", "/api/v1/diagnoses/"+id, tc.token, tc.body).Code; got != tc.want {
			t.Errorf("patch %s: %d, want %d", name, got, tc.want)
		}
	}

	// Remove: soft, hidden by default, visible with include_removed.
	if got := e.do("DELETE", "/api/v1/diagnoses/"+id, nurse, "").Code; got != 403 {
		t.Errorf("nurse delete: %d", got)
	}
	if got := e.do("DELETE", "/api/v1/diagnoses/"+id, docB, "").Code; got != 404 {
		t.Errorf("facility B delete: %d", got)
	}
	if rec := e.do("DELETE", "/api/v1/diagnoses/"+id+"?reason=wrong+patient", doc, ""); rec.Code != 204 || rec.Body.Len() != 0 {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	if got := e.do("DELETE", "/api/v1/diagnoses/"+id, doc, "").Code; got != 404 {
		t.Errorf("delete twice: %d", got)
	}
	if m := decode(t, e.do("GET", "/api/v1/patients/"+patKen+"/diagnoses", doc, "")); len(m["data"].([]any)) != 1 {
		t.Errorf("removed entry still listed: %v", m)
	}
	m = decode(t, e.do("GET", "/api/v1/patients/"+patKen+"/diagnoses?include_removed=true&status=resolved", doc, ""))
	rows := m["data"].([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["removed_reason"] != "wrong patient" || rows[0].(map[string]any)["removed_at"] == nil {
		t.Errorf("include_removed: %v", m)
	}
}
