package labshttp_test

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/auth/authtest"
	authservice "github.com/sangmul/medikmu-backend/internal/auth/service"
	"github.com/sangmul/medikmu-backend/internal/labs/domain"
	labshttp "github.com/sangmul/medikmu-backend/internal/labs/http"
	"github.com/sangmul/medikmu-backend/internal/labs/labstest"
	"github.com/sangmul/medikmu-backend/internal/labs/service"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/idempotency"
)

const (
	facA   = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	facB   = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	patKen = "c0000000-0000-4000-8000-00000000000c"
	patBob = "c0000000-0000-4000-8000-0000000000bb"
	visKen = "d0000000-0000-4000-8000-00000000000d"
)

type env struct {
	handler   func(method, path, token, body string, headers ...string) *httptest.ResponseRecorder
	authStore *authtest.MemStore
	auth      *authservice.Service
	visits    *labstest.Visits
	store     *labstest.Store
	audit     *audit.Memory
}

func newEnv(t *testing.T) *env {
	t.Helper()
	as := authtest.NewMemStore()
	auth, err := authservice.New(as, authservice.Config{JWTSecret: []byte("test-secret-test-secret-test-secret-123"), AccessTTL: time.Hour, RefreshTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	st := labstest.NewStore(
		domain.Test{Code: "CBC", Name: "Complete blood count", Sample: "blood", Tube: "Purple tube (EDTA)", TATMinutes: 120, BPJSCovered: true, PriceIDR: 75000,
			Analytes: []domain.Analyte{{Code: "HGB", Name: "Hemoglobin", Unit: "g/dL", RefLow: 11, RefHigh: 14}}},
		domain.Test{Code: "CRP", Name: "CRP", Label: "C-reactive protein (CRP)", Sample: "blood", TATMinutes: 180, PriceIDR: 90000},
	)
	visits, patients := labstest.NewVisits(), labstest.NewPatients()
	patients.Add(facA, patKen, "private")
	patients.Add(facB, patBob, "private")
	au := &audit.Memory{}
	svc := service.New(st, au, visits, patients, service.WithClock(func() time.Time { return time.Date(2026, 12, 2, 3, 12, 0, 0, time.UTC) }))
	h := labshttp.New(svc, auth.VerifyAccessToken, labshttp.WithIdempotency(idempotency.NewMemory()))
	router := httpx.NewRouter(config.Config{}, h.Mount)
	e := &env{authStore: as, auth: auth, visits: visits, store: st, audit: au}
	e.handler = func(method, path, token, body string, headers ...string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		for i := 0; i+1 < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	return e
}

// login registers a user in a facility and returns the access token and the user id.
func (e *env) login(t *testing.T, email, facility, role, name string) (string, string) {
	t.Helper()
	pair, err := e.auth.Register(t.Context(), authservice.RegisterInput{Email: email, Password: "correct-horse", FullName: name})
	if err != nil {
		t.Fatal(err)
	}
	p, _ := e.auth.VerifyAccessToken(pair.AccessToken)
	e.authStore.AddMembership(p.UserID, facility, role)
	e.store.People[p.UserID] = name
	pair, err = e.auth.SwitchFacility(t.Context(), p.UserID, pair.RefreshToken, facility)
	if err != nil {
		t.Fatal(err)
	}
	return pair.AccessToken, p.UserID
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

func TestCatalogAndDestinations(t *testing.T) {
	e := newEnv(t)
	staff, _ := e.login(t, "rina@a.test", facA, "staff", "Rina")
	admin, _ := e.login(t, "adm@a.test", facA, "admin", "Admin")

	rec := e.handler("GET", "/api/v1/lab-catalog?q=c-reactive", staff, "")
	m := decode(t, rec)
	data, _ := m["data"].([]any)
	if rec.Code != 200 || m["quick_tat_minutes"] != float64(60) || len(data) != 1 {
		t.Fatalf("catalog: %d %s", rec.Code, rec.Body)
	}
	crp := data[0].(map[string]any)
	if crp["code"] != "CRP" || crp["label"] != "C-reactive protein (CRP)" || crp["price_idr"] != float64(90000) || len(crp["analytes"].([]any)) != 0 {
		t.Errorf("crp: %v", crp)
	}
	all := decode(t, e.handler("GET", "/api/v1/lab-catalog", staff, ""))["data"].([]any)
	cbc := all[0].(map[string]any)
	if cbc["label"] != nil || cbc["tat_minutes"] != float64(120) || cbc["bpjs_covered"] != true || cbc["analytes"].([]any)[0].(map[string]any)["ref_high"] != float64(14) {
		t.Errorf("cbc: %v", cbc)
	}
	if rec := e.handler("GET", "/api/v1/lab-catalog?limit=0", staff, ""); rec.Code != 422 {
		t.Errorf("limit 0: %d", rec.Code)
	}
	if rec := e.handler("GET", "/api/v1/lab-catalog", "", ""); rec.Code != 401 {
		t.Errorf("anonymous: %d", rec.Code)
	}

	if rec := e.handler("POST", "/api/v1/lab-destinations", staff, `{"name":"Lab Medika Kemang"}`); rec.Code != 403 {
		t.Errorf("staff adds: %d", rec.Code)
	}
	rec = e.handler("POST", "/api/v1/lab-destinations", admin, `{"name":"Lab Medika Kemang"}`)
	if rec.Code != 201 || decode(t, rec)["scope"] != "facility" {
		t.Fatalf("add: %d %s", rec.Code, rec.Body)
	}
	if rec := e.handler("POST", "/api/v1/lab-destinations", admin, `{"name":"lab medika kemang"}`); rec.Code != 409 {
		t.Errorf("duplicate: %d", rec.Code)
	} else if code, _ := errOf(t, rec); code != "name_taken" {
		t.Errorf("code %s", code)
	}
	if rec := e.handler("POST", "/api/v1/lab-destinations", admin, `{"name":""}`); rec.Code != 422 {
		t.Errorf("blank: %d", rec.Code)
	}
	ds := decode(t, e.handler("GET", "/api/v1/lab-destinations", staff, ""))["data"].([]any)
	if len(ds) != 4 || ds[0].(map[string]any)["id"] != "global:prodia" || ds[3].(map[string]any)["name"] != "Lab Medika Kemang" {
		t.Errorf("destinations: %v", ds)
	}
}

func TestOrderEndpoints(t *testing.T) {
	e := newEnv(t)
	doc, docID := e.login(t, "dok@a.test", facA, "doctor", "dr. Anindya")
	nurse, _ := e.login(t, "dewi@a.test", facA, "nurse", "Nurse Dewi")
	staff, _ := e.login(t, "rina@a.test", facA, "staff", "Rina")
	admin, _ := e.login(t, "adm@a.test", facA, "admin", "Admin")
	docB, _ := e.login(t, "dokb@b.test", facB, "doctor", "dr. B")
	e.visits.Add(facA, domain.VisitRef{ID: visKen, PatientID: patKen, DoctorID: docID, Status: "in_room"})

	body := `{"patient_id":"` + patKen + `","visit_id":"` + visKen + `","tests":["CBC","CRP"],"priority":"routine","destination":"internal","external_lab_name":null,"wait_for_visit":true,"reason":"Mild anemia"}`
	for name, tok := range map[string]string{"nurse": nurse, "staff": staff, "admin": admin} {
		if rec := e.handler("POST", "/api/v1/lab-orders", tok, body); rec.Code != 403 {
			t.Errorf("%s creates: %d", name, rec.Code)
		}
	}
	rec := e.handler("POST", "/api/v1/lab-orders", doc, body, "Idempotency-Key", "key-1")
	m := decode(t, rec)
	if rec.Code != 201 || rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Location") != "/api/v1/lab-orders/"+m["id"].(string) {
		t.Fatalf("create: %d %s %v", rec.Code, rec.Body, rec.Header())
	}
	items := m["items"].([]any)
	if m["order_number"] != "ORD-26-000001" || m["status"] != "open" || m["wait_for_visit"] != true || m["fasting_required"] != false || m["external_lab_name"] != nil ||
		m["visit_id"] != visKen || len(m["warnings"].([]any)) != 0 || len(items) != 2 || m["ordered_at"] != "2026-12-02T03:12:00Z" ||
		m["patient"].(map[string]any)["id"] != patKen || m["ordered_by"].(map[string]any)["full_name"] != "dr. Anindya" {
		t.Fatalf("body: %v", m)
	}
	it := items[0].(map[string]any)
	if it["test_code"] != "CBC" || it["accession"] != "LAB-26-000001" || it["status"] != "waiting_for_sample" || it["result_id"] == "" || it["test_name"] != "Complete blood count" {
		t.Errorf("item: %v", it)
	}
	if e.visits.Status(visKen) != "at_lab" {
		t.Errorf("visit %s", e.visits.Status(visKen))
	}
	// The same Idempotency-Key replays the response without a second order.
	again := e.handler("POST", "/api/v1/lab-orders", doc, body, "Idempotency-Key", "key-1")
	if again.Code != 201 || decode(t, again)["id"] != m["id"] {
		t.Errorf("replay: %d %s", again.Code, again.Body)
	}
	id := m["id"].(string)

	// Read: doctor, nurse, admin and staff; list: not staff; other facility 404.
	for name, tok := range map[string]string{"doctor": doc, "nurse": nurse, "admin": admin, "staff": staff} {
		if rec := e.handler("GET", "/api/v1/lab-orders/"+id, tok, ""); rec.Code != 200 {
			t.Errorf("%s get: %d", name, rec.Code)
		}
	}
	if rec := e.handler("GET", "/api/v1/lab-orders/"+id, docB, ""); rec.Code != 404 {
		t.Errorf("B get: %d", rec.Code)
	}
	if rec := e.handler("GET", "/api/v1/lab-orders", staff, ""); rec.Code != 403 {
		t.Errorf("staff list: %d", rec.Code)
	}
	list := decode(t, e.handler("GET", "/api/v1/lab-orders?patient_id="+patKen+"&status=open&limit=1", nurse, ""))
	if rows := list["data"].([]any); len(rows) != 1 || list["next_cursor"] != nil || rows[0].(map[string]any)["warnings"] != nil {
		t.Errorf("list: %v", list)
	}
	if rows := decode(t, e.handler("GET", "/api/v1/lab-orders", docB, ""))["data"].([]any); len(rows) != 0 {
		t.Errorf("B lists A: %v", rows)
	}
	for _, q := range []string{"?status=x", "?limit=abc", "?cursor=!!", "?from=nope", "?patient_id=zz"} {
		if rec := e.handler("GET", "/api/v1/lab-orders"+q, doc, ""); rec.Code != 422 {
			t.Errorf("%s: %d", q, rec.Code)
		}
	}

	// Cancel: nurse 403, other facility 404, ordering doctor 200 and the visit returns.
	if rec := e.handler("POST", "/api/v1/lab-orders/"+id+"/cancel", nurse, `{}`); rec.Code != 403 {
		t.Errorf("nurse cancel: %d", rec.Code)
	}
	if rec := e.handler("POST", "/api/v1/lab-orders/"+id+"/cancel", docB, `{}`); rec.Code != 404 {
		t.Errorf("B cancel: %d", rec.Code)
	}
	rec = e.handler("POST", "/api/v1/lab-orders/"+id+"/cancel", doc, `{"reason":"Ordered for the wrong patient"}`)
	if rec.Code != 200 || decode(t, rec)["status"] != "cancelled" || e.visits.Status(visKen) != "in_room" {
		t.Fatalf("cancel: %d %s visit %s", rec.Code, rec.Body, e.visits.Status(visKen))
	}

	// A result blocks the cancel with 409 order_has_results.
	m = decode(t, e.handler("POST", "/api/v1/lab-orders", doc, strings.Replace(body, `"wait_for_visit":true`, `"wait_for_visit":false`, 1)))
	e.store.MarkResulted(m["id"].(string))
	if rec := e.handler("POST", "/api/v1/lab-orders/"+m["id"].(string)+"/cancel", admin, ``); rec.Code != 409 {
		t.Errorf("cancel with results: %d", rec.Code)
	} else if code, _ := errOf(t, rec); code != "order_has_results" {
		t.Errorf("code %s", code)
	}
}

func TestCreateOrderErrors(t *testing.T) {
	e := newEnv(t)
	doc, docID := e.login(t, "dok@a.test", facA, "doctor", "dr. Anindya")
	docB, _ := e.login(t, "dokb@b.test", facB, "doctor", "dr. B")
	e.visits.Add(facA, domain.VisitRef{ID: visKen, PatientID: patKen, DoctorID: docID, Status: "in_room"})
	e.visits.Add(facA, domain.VisitRef{ID: "d0000000-0000-4000-8000-0000000000d9", PatientID: patKen, DoctorID: docID, Status: "done"})

	rec := e.handler("POST", "/api/v1/lab-orders", doc, `{"patient_id":"`+patKen+`","tests":["CBC","XYZ"],"priority":"routine","destination":"external"}`)
	code, details := errOf(t, rec)
	if rec.Code != 422 || code != "invalid_request" || details["tests[1]"] != "unknown test code XYZ" || details["external_lab_name"] != "required for an outside lab" {
		t.Errorf("validation: %d %s", rec.Code, rec.Body)
	}
	if rec := e.handler("POST", "/api/v1/lab-orders", doc, `{"patient_id":"`+patKen+`"`); rec.Code != 400 {
		t.Errorf("bad json: %d", rec.Code)
	}
	closed := `{"patient_id":"` + patKen + `","visit_id":"d0000000-0000-4000-8000-0000000000d9","tests":["CBC"],"priority":"routine","destination":"internal"}`
	if rec := e.handler("POST", "/api/v1/lab-orders", doc, closed); rec.Code != 409 {
		t.Errorf("closed visit: %d", rec.Code)
	} else if code, _ := errOf(t, rec); code != "visit_closed" {
		t.Errorf("code %s", code)
	}
	foreign := `{"patient_id":"` + patKen + `","tests":["CBC"],"priority":"routine","destination":"internal"}`
	if rec := e.handler("POST", "/api/v1/lab-orders", docB, foreign); rec.Code != 404 {
		t.Errorf("patient of A as B: %d", rec.Code)
	}

	// Outside lab: no visit move, a warning only for an internal wait that cannot be honoured.
	ext := `{"patient_id":"` + patKen + `","visit_id":"` + visKen + `","tests":["CRP"],"priority":"urgent","destination":"external","external_lab_name":"Prodia","wait_for_visit":true}`
	rec = e.handler("POST", "/api/v1/lab-orders", doc, ext)
	m := decode(t, rec)
	if rec.Code != 201 || m["wait_for_visit"] != false || m["external_lab_name"] != "Prodia" || m["items"].([]any)[0].(map[string]any)["status"] != "sent_external" ||
		e.visits.Status(visKen) != "in_room" {
		t.Errorf("external: %d %s", rec.Code, rec.Body)
	}
	e.visits.Add(facA, domain.VisitRef{ID: visKen, PatientID: patKen, DoctorID: docID, Status: "waiting"})
	rec = e.handler("POST", "/api/v1/lab-orders", doc, strings.Replace(foreign, `"internal"`, `"internal","visit_id":"`+visKen+`","wait_for_visit":true`, 1))
	if w, _ := decode(t, rec)["warnings"].([]any); rec.Code != 201 || len(w) != 1 || w[0] != "visit_not_in_room" {
		t.Errorf("warning: %d %s", rec.Code, rec.Body)
	}
}
