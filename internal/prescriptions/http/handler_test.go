package rxhttp_test

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/auth/authtest"
	authservice "github.com/sangmul/medikmu-backend/internal/auth/service"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/idempotency"
	"github.com/sangmul/medikmu-backend/internal/prescriptions/domain"
	rxhttp "github.com/sangmul/medikmu-backend/internal/prescriptions/http"
	"github.com/sangmul/medikmu-backend/internal/prescriptions/rxtest"
	"github.com/sangmul/medikmu-backend/internal/prescriptions/service"
)

const (
	facA     = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	facB     = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	patKen   = "c0000000-0000-4000-8000-00000000000c"
	patBob   = "c0000000-0000-4000-8000-0000000000bb"
	visKen   = "d0000000-0000-4000-8000-00000000000d"
	visBob   = "d0000000-0000-4000-8000-0000000000bb"
	pharmaID = "f0000000-0000-4000-8000-0000000000f1"
)

type env struct {
	handler   func(method, path, token, body string, headers ...string) *httptest.ResponseRecorder
	authStore *authtest.MemStore
	auth      *authservice.Service
	store     *rxtest.Store
	signer    *rxtest.Signer
	safety    *rxtest.Safety
	visits    *rxtest.Visits
	audit     *audit.Memory
	settings  *rxtest.Settings
	notifier  *rxtest.Notifier
	dispense  *rxtest.Dispenser
}

func newEnv(t *testing.T) *env {
	t.Helper()
	as := authtest.NewMemStore()
	auth, err := authservice.New(as, authservice.Config{JWTSecret: []byte("test-secret-test-secret-test-secret-123"), AccessTTL: time.Hour, RefreshTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	patients := rxtest.NewPatients()
	patients.Add(facA, domain.PatientProfile{ID: patKen, FullName: "Salsabila Nur", BirthDate: "2024-07-14"}, "RM-000009")
	patients.Add(facB, domain.PatientProfile{ID: patBob, FullName: "Bob", BirthDate: "1990-01-01"}, "RM-1")
	visits := rxtest.NewVisits()
	visits.Add(facA, domain.VisitRef{ID: visKen, PatientID: patKen, Status: "in_room"})
	visits.Add(facB, domain.VisitRef{ID: visBob, PatientID: patBob, Status: "in_room"})
	st := rxtest.NewStore(patients)
	e := &env{authStore: as, auth: auth, store: st, signer: rxtest.NewSigner(), safety: &rxtest.Safety{}, visits: visits, audit: &audit.Memory{},
		settings: &rxtest.Settings{Required: map[string]bool{}}, notifier: &rxtest.Notifier{}, dispense: &rxtest.Dispenser{}}
	st.Facilities[facA] = "Klinik Sehat Bersama"
	svc := service.New(st, e.audit, visits, patients, service.WithSigner(e.signer), service.WithSafety(e.safety), service.WithReference(rxtest.NewReference()), service.WithPharmacies(&rxtest.Pharmacies{Names: map[string]string{pharmaID: "Apotek Klinik Sehat Bersama"}}),
		service.WithWeights(&rxtest.Weights{ByPatient: map[string]float64{patKen: 11.8}}), service.WithClock(func() time.Time { return time.Date(2026, 12, 2, 3, 14, 0, 0, time.UTC) }),
		service.WithPharmacyStore(st), service.WithSettings(e.settings), service.WithNotifier(e.notifier), service.WithDispenser(e.dispense))
	h := rxhttp.New(svc, auth.VerifyAccessToken, rxhttp.WithIdempotency(idempotency.NewMemory()))
	router := httpx.NewRouter(config.Config{}, h.Mount)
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

func (e *env) login(t *testing.T, email, facility, role, name string) string {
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
	return pair.AccessToken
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

const createBody = `{
  "patient_id": "` + patKen + `",
  "visit_id": "` + visKen + `",
  "items": [
    {"medicine_code": "PARACETAMOL_SYR_120", "name": "Paracetamol syrup", "strength": "120 mg / 5 mL", "dose": "5 mL", "frequency": "3 times a day, after meals",
     "doses_per_day": 3, "duration": "3 days", "quantity": "1 bottle (60 mL)", "instructions": "Give only if fever is above 38 C.", "compound": null},
    {"name": "Compound powder packets", "strength": "3 ingredients", "dose": "1 packet", "frequency": "3 times a day, after meals", "doses_per_day": 3, "duration": "3 days",
     "quantity": "10 packets", "quantity_count": 10, "instructions": "Mix one packet with a little water or milk.",
     "compound": {"form": "powder_packets", "ingredients": [
        {"agent_code": "PARACETAMOL", "name": "Paracetamol", "amount": "120"}, {"agent_code": "AMBROXOL", "name": "Ambroxol", "amount": "5"}, {"agent_code": "CTM", "name": "Chlorpheniramine (CTM)", "amount": "1"}]}}
  ]
}`

func TestCreateReadUpdateDelete(t *testing.T) {
	e := newEnv(t)
	doc := e.login(t, "anindya@a.test", facA, "doctor", "dr. Anindya Prameswari, Sp.A")

	rec := e.handler("POST", "/api/v1/prescriptions", doc, createBody)
	m := decode(t, rec)
	if rec.Code != 201 || rec.Header().Get("Location") != "/api/v1/prescriptions/"+m["id"].(string) || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("create: %d %s %v", rec.Code, rec.Body, rec.Header())
	}
	id := m["id"].(string)
	patient := m["patient"].(map[string]any)
	items := m["items"].([]any)
	first, second := items[0].(map[string]any), items[1].(map[string]any)
	if m["number"] != nil || m["status"] != "draft" || m["signed_at"] != nil || m["destination"] != nil || m["weight_kg"] != 11.8 || m["weight_source"] != "measured" || m["visit_id"] != visKen ||
		patient["full_name"] != "Salsabila Nur" || patient["mrn"] != "RM-000009" || patient["birth_date"] != "2024-07-14" ||
		m["doctor"].(map[string]any)["full_name"] != "dr. Anindya Prameswari, Sp.A" || len(items) != 2 {
		t.Errorf("draft: %v", m)
	}
	if first["id"] == "" || first["compound"] != nil || first["doses_per_day"] != float64(3) || first["medicine_code"] != "PARACETAMOL_SYR_120" || first["instructions"] != "Give only if fever is above 38 C." ||
		second["medicine_code"] != nil || second["quantity_count"] != float64(10) || len(second["compound"].(map[string]any)["ingredients"].([]any)) != 3 ||
		second["compound"].(map[string]any)["ingredients"].([]any)[2].(map[string]any)["amount"] != "1" {
		t.Errorf("items: %v", items)
	}

	rec = e.handler("GET", "/api/v1/prescriptions/"+id, doc, "")
	d := decode(t, rec)
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" || d["status_history"] == nil || len(d["status_history"].([]any)) != 0 || d["verified_by_name"] != nil ||
		d["return_reason"] != nil || d["pharmacy_note"] != nil || d["collected_by"] != nil || d["voided_at"] != nil {
		t.Errorf("get: %d %v", rec.Code, d)
	}

	rec = e.handler("PUT", "/api/v1/prescriptions/"+id, doc, `{"weight_kg": 12.5, "weight_source": "manual", "items": [{"name":"Cetirizine","dose":"1 tablet","frequency":"Once a day","duration":"5 days"}]}`)
	m = decode(t, rec)
	if rec.Code != 200 || len(m["items"].([]any)) != 1 || m["weight_kg"] != 12.5 || m["weight_source"] != "manual" || m["visit_id"] != nil {
		t.Errorf("update: %d %v", rec.Code, m)
	}
	if rec := e.handler("PUT", "/api/v1/prescriptions/"+id, doc, `{"patient_id":"`+patBob+`","items":[{"name":"X","dose":"1","frequency":"1","duration":"1"}]}`); rec.Code != 422 {
		t.Errorf("patient change: %d", rec.Code)
	}

	if rec := e.handler("DELETE", "/api/v1/prescriptions/"+id, doc, ""); rec.Code != 204 {
		t.Errorf("delete: %d %s", rec.Code, rec.Body)
	}
	if rec := e.handler("GET", "/api/v1/prescriptions/"+id, doc, ""); rec.Code != 404 {
		t.Errorf("deleted: %d", rec.Code)
	}
}

func TestValidationDetails(t *testing.T) {
	e := newEnv(t)
	doc := e.login(t, "anindya@a.test", facA, "doctor", "dr. Anindya")
	body := `{"patient_id":"` + patKen + `","items":[{"name":"A","dose":"","frequency":"1","duration":"1"},
	  {"name":"B","dose":"1","frequency":"1","duration":"1","compound":{"form":"capsules","ingredients":[]}}]}`
	rec := e.handler("POST", "/api/v1/prescriptions", doc, body)
	code, details := errOf(t, rec)
	if rec.Code != 422 || code != "invalid_request" || details["items[0].dose"] != "required" || details["items[1].compound.ingredients"] != "add at least one ingredient" {
		t.Errorf("details: %d %s", rec.Code, rec.Body)
	}
	code, details = errOf(t, e.handler("POST", "/api/v1/prescriptions", doc, `{"patient_id":"`+patKen+`","items":[]}`))
	if code != "invalid_request" || details["items"] != "add at least one medicine" {
		t.Errorf("no items: %s %v", code, details)
	}
	if rec := e.handler("POST", "/api/v1/prescriptions", doc, `{"patient_id":"`+patKen+`","items":[],"surprise":1}`); rec.Code != 400 {
		t.Errorf("unknown field: %d", rec.Code)
	}
	if rec := e.handler("POST", "/api/v1/prescriptions", doc, `{"patient_id":"`+patBob+`","items":[{"name":"A","dose":"1","frequency":"1","duration":"1"}]}`); rec.Code != 404 {
		t.Errorf("patient of another facility: %d", rec.Code)
	}
	if rec := e.handler("POST", "/api/v1/prescriptions", doc, `{"patient_id":"`+patKen+`","visit_id":"`+visBob+`","items":[{"name":"A","dose":"1","frequency":"1","duration":"1"}]}`); rec.Code != 404 {
		t.Errorf("visit of another facility: %d", rec.Code)
	}
}

func TestRolesAndFacilities(t *testing.T) {
	e := newEnv(t)
	doc := e.login(t, "anindya@a.test", facA, "doctor", "dr. Anindya")
	doc2 := e.login(t, "budi@a.test", facA, "doctor", "dr. Budi")
	nurse := e.login(t, "dewi@a.test", facA, "nurse", "Nurse Dewi")
	pharm := e.login(t, "wulan@a.test", facA, "pharmacist", "apt. Wulan")
	admin := e.login(t, "adm@a.test", facA, "admin", "Admin")
	docB := e.login(t, "dokb@b.test", facB, "doctor", "dr. B")
	id := decode(t, e.handler("POST", "/api/v1/prescriptions", doc, createBody))["id"].(string)

	for name, token := range map[string]string{"nurse": nurse, "pharmacist": pharm} {
		for _, c := range []struct{ method, path, body string }{
			{"POST", "/api/v1/prescriptions", createBody}, {"GET", "/api/v1/prescriptions", ""}, {"GET", "/api/v1/prescriptions/" + id, ""},
			{"PUT", "/api/v1/prescriptions/" + id, createBody}, {"DELETE", "/api/v1/prescriptions/" + id, ""},
			{"POST", "/api/v1/prescriptions/" + id + "/sign", `{"destination":{"kind":"paper"},"signing_pin":"482916"}`},
			{"POST", "/api/v1/prescriptions/" + id + "/void", `{"reason":"x"}`}, {"GET", "/api/v1/patients/" + patKen + "/medications", ""},
		} {
			if rec := e.handler(c.method, c.path, token, c.body); rec.Code != 403 {
				t.Errorf("%s %s %s: %d", name, c.method, c.path, rec.Code)
			}
		}
	}
	// Nobody without a token, and an admin cannot write.
	if rec := e.handler("GET", "/api/v1/prescriptions", "", ""); rec.Code != 401 {
		t.Errorf("anonymous: %d", rec.Code)
	}
	if rec := e.handler("POST", "/api/v1/prescriptions", admin, createBody); rec.Code != 403 {
		t.Errorf("admin creates: %d", rec.Code)
	}
	// Doctors only edit and sign their own; the other doctor and the admin do not even see a draft.
	for name, token := range map[string]string{"other doctor": doc2, "admin": admin, "doctor of facility B": docB} {
		if rec := e.handler("GET", "/api/v1/prescriptions/"+id, token, ""); rec.Code != 404 {
			t.Errorf("%s reads a draft: %d", name, rec.Code)
		}
	}
	rec := e.handler("POST", "/api/v1/prescriptions/"+id+"/sign", doc, `{"destination":{"kind":"paper"},"signing_pin":"482916"}`)
	if rec.Code != 200 {
		t.Fatalf("sign: %d %s", rec.Code, rec.Body)
	}
	if rec := e.handler("PUT", "/api/v1/prescriptions/"+id, doc2, createBody); rec.Code != 403 {
		t.Errorf("other doctor edits a signed prescription: %d", rec.Code)
	}
	if rec := e.handler("GET", "/api/v1/prescriptions/"+id, doc2, ""); rec.Code != 200 {
		t.Errorf("other doctor reads a signed one: %d", rec.Code)
	}
	if rec := e.handler("GET", "/api/v1/prescriptions/"+id, admin, ""); rec.Code != 200 {
		t.Errorf("admin reads: %d", rec.Code)
	}
	if rec := e.handler("GET", "/api/v1/prescriptions/"+id, docB, ""); rec.Code != 404 {
		t.Errorf("facility B: %d", rec.Code)
	}
	if rec := e.handler("POST", "/api/v1/prescriptions/"+id+"/void", doc2, `{"reason":"x"}`); rec.Code != 403 {
		t.Errorf("other doctor voids: %d", rec.Code)
	}
	if rec := e.handler("POST", "/api/v1/prescriptions/"+id+"/void", admin, `{"reason":"Wrong dose written"}`); rec.Code != 200 || decode(t, rec)["status"] != "void" {
		t.Errorf("admin voids: %d %s", rec.Code, rec.Body)
	}
}

func TestSign(t *testing.T) {
	e := newEnv(t)
	doc := e.login(t, "anindya@a.test", facA, "doctor", "dr. Anindya")
	post := func(id, body string, headers ...string) *httptest.ResponseRecorder {
		return e.handler("POST", "/api/v1/prescriptions/"+id+"/sign", doc, body, headers...)
	}
	create := func() string {
		return decode(t, e.handler("POST", "/api/v1/prescriptions", doc, createBody))["id"].(string)
	}
	id := create()

	// Validation and PIN problems leave the draft alone.
	code, details := errOf(t, post(id, `{"destination":{"kind":"fax"},"signing_pin":"482916"}`))
	if code != "invalid_request" || details["destination.kind"] == nil {
		t.Errorf("kind: %s %v", code, details)
	}
	if code, _ := errOf(t, post(id, `{"destination":{"kind":"paper"}}`)); code != "invalid_pin" {
		t.Errorf("no pin: %s", code)
	}
	e.signer.Err = &domain.SigningLockedError{RetryAfter: 90 * time.Second}
	rec := post(id, `{"destination":{"kind":"paper"},"signing_pin":"482916"}`)
	code, details = errOf(t, rec)
	if rec.Code != 423 || code != "signing_locked" || rec.Header().Get("Retry-After") != "90" || details["retry_after_seconds"] != "90" {
		t.Errorf("locked: %d %s %v", rec.Code, rec.Body, rec.Header())
	}
	e.signer.Err = domain.ErrPinNotSet
	if rec := post(id, `{"destination":{"kind":"paper"},"signing_pin":"482916"}`); rec.Code != 409 {
		t.Errorf("pin not set: %d", rec.Code)
	} else if code, _ := errOf(t, rec); code != "signing_pin_not_set" {
		t.Errorf("code %s", code)
	}
	e.signer.Err = nil
	if code, details := errOf(t, post(id, `{"destination":{"kind":"pharmacy","pharmacy_id":"d2e3f4a5-b6c7-4d8e-9f0a-1b2c3d4e5f6a"},"signing_pin":"482916"}`)); code != "pharmacy_not_found" || details["destination.pharmacy_id"] == nil {
		t.Errorf("pharmacy: %s %v", code, details)
	}

	// A stop-level safety issue blocks signing with details keyed by line; warnings do not.
	e.safety.Issues = []domain.SafetyIssue{{ItemIndex: 0, Level: "stop", Code: "penicillin_allergy", Message: "Amoxicillin syrup is a penicillin-class medicine and the patient is allergic."}}
	rec = post(id, `{"destination":{"kind":"paper"},"signing_pin":"482916"}`)
	code, details = errOf(t, rec)
	if rec.Code != 422 || code != "safety_check_failed" || details["items[0]"] != "Amoxicillin syrup is a penicillin-class medicine and the patient is allergic." {
		t.Errorf("safety: %d %s", rec.Code, rec.Body)
	}
	e.safety.Issues = []domain.SafetyIssue{{ItemIndex: 1, Level: "warning", Code: "dose_high", Message: "Check the dose."}}

	// Signed and sent, completing the visit.
	rec = post(id, `{"destination":{"kind":"pharmacy","pharmacy_id":"`+pharmaID+`"},"complete_visit":true,"signing_pin":"482916"}`, "Idempotency-Key", "sign-1")
	m := decode(t, rec)
	dest, _ := m["destination"].(map[string]any)
	safety, _ := m["safety"].(map[string]any)
	if rec.Code != 200 || m["number"] != "RX-26-000001" || m["status"] != "sent_to_pharmacy" || m["signed_at"] != "2026-12-02T03:14:00Z" || dest["kind"] != "pharmacy" ||
		dest["pharmacy_id"] != pharmaID || dest["pharmacy_name"] != "Apotek Klinik Sehat Bersama" || safety["ok"] != true || len(safety["issues"].([]any)) != 1 || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("sign: %d %s", rec.Code, rec.Body)
	}
	if e.visits.Status(visKen) != "done" {
		t.Errorf("visit: %s", e.visits.Status(visKen))
	}
	// The same Idempotency-Key replays the answer (no 409 rx_signed, no second signature); a new key conflicts.
	again := post(id, `{"destination":{"kind":"pharmacy","pharmacy_id":"`+pharmaID+`"},"complete_visit":true,"signing_pin":"482916"}`, "Idempotency-Key", "sign-1")
	if again.Code != 200 || decode(t, again)["number"] != "RX-26-000001" {
		t.Errorf("replay: %d %s", again.Code, again.Body)
	}
	if rec := post(id, `{"destination":{"kind":"paper"},"signing_pin":"482916"}`, "Idempotency-Key", "sign-2"); rec.Code != 409 {
		t.Errorf("sign twice: %d", rec.Code)
	} else if code, _ := errOf(t, rec); code != "rx_signed" {
		t.Errorf("code %s", code)
	}
	if rec := e.handler("PUT", "/api/v1/prescriptions/"+id, doc, createBody); rec.Code != 409 {
		t.Errorf("update signed: %d", rec.Code)
	}
	if rec := e.handler("DELETE", "/api/v1/prescriptions/"+id, doc, ""); rec.Code != 409 {
		t.Errorf("delete signed: %d", rec.Code)
	}

	// A visit that cannot be completed still leaves the prescription signed.
	e.visits.CompleteErr = fmt.Errorf("appointments down")
	id2 := create()
	rec = post(id2, `{"destination":{"kind":"paper"},"complete_visit":true,"signing_pin":"482916"}`)
	if code, _ := errOf(t, rec); rec.Code != 409 || code != "visit_not_completed" {
		t.Errorf("visit: %d %s", rec.Code, rec.Body)
	}
	if got := decode(t, e.handler("GET", "/api/v1/prescriptions/"+id2, doc, "")); got["status"] != "signed" || got["number"] != "RX-26-000002" {
		t.Errorf("after: %v", got)
	}
}

func TestIdempotentCreate(t *testing.T) {
	e := newEnv(t)
	doc := e.login(t, "anindya@a.test", facA, "doctor", "dr. Anindya")
	first := e.handler("POST", "/api/v1/prescriptions", doc, createBody, "Idempotency-Key", "k-1")
	second := e.handler("POST", "/api/v1/prescriptions", doc, createBody, "Idempotency-Key", "k-1")
	if first.Code != 201 || second.Code != 201 || decode(t, first)["id"] != decode(t, second)["id"] {
		t.Fatalf("replay: %d %d", first.Code, second.Code)
	}
	if n := len(decode(t, e.handler("GET", "/api/v1/prescriptions", doc, ""))["data"].([]any)); n != 1 {
		t.Errorf("one prescription expected, got %d", n)
	}
}

func TestListVoidAndMedications(t *testing.T) {
	e := newEnv(t)
	doc := e.login(t, "anindya@a.test", facA, "doctor", "dr. Anindya")
	admin := e.login(t, "adm@a.test", facA, "admin", "Admin")
	var ids []string
	for range 3 {
		id := decode(t, e.handler("POST", "/api/v1/prescriptions", doc, createBody))["id"].(string)
		ids = append(ids, id)
		if rec := e.handler("POST", "/api/v1/prescriptions/"+id+"/sign", doc, `{"destination":{"kind":"paper"},"signing_pin":"482916"}`); rec.Code != 200 {
			t.Fatalf("sign: %d %s", rec.Code, rec.Body)
		}
	}
	draft := decode(t, e.handler("POST", "/api/v1/prescriptions", doc, createBody))["id"].(string)

	rec := e.handler("GET", "/api/v1/prescriptions?limit=2&status=signed,sent_to_pharmacy", doc, "")
	m := decode(t, rec)
	rows := m["data"].([]any)
	if rec.Code != 200 || len(rows) != 2 || m["next_cursor"] == nil || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("list: %d %s", rec.Code, rec.Body)
	}
	row := rows[0].(map[string]any)
	if row["items_summary"] != "Paracetamol syrup, Compound powder packets" || row["number"] != "RX-26-000003" || row["status"] != "signed" || row["destination"] != nil ||
		row["patient"].(map[string]any)["full_name"] != "Salsabila Nur" || row["items"] != nil {
		t.Errorf("summary: %v", row)
	}
	next := decode(t, e.handler("GET", "/api/v1/prescriptions?limit=2&status=signed&cursor="+m["next_cursor"].(string), admin, ""))
	if len(next["data"].([]any)) != 1 || next["next_cursor"] != nil {
		t.Errorf("page 2: %v", next)
	}
	for _, q := range []string{"limit=0", "limit=abc", "limit=101", "status=bogus", "cursor=!!!", "from=2026-99-01", "patient_id=x"} {
		if rec := e.handler("GET", "/api/v1/prescriptions?"+q, doc, ""); rec.Code != 422 {
			t.Errorf("%s: %d", q, rec.Code)
		}
	}
	if all := decode(t, e.handler("GET", "/api/v1/prescriptions", admin, ""))["data"].([]any); len(all) != 3 {
		t.Errorf("an admin sees the signed ones only: %d (draft %s)", len(all), draft)
	}

	// Medicines: three signed prescriptions of two lines each; a draft and a void one do not count.
	rec = e.handler("GET", "/api/v1/patients/"+patKen+"/medications", doc, "")
	meds := decode(t, rec)["data"].([]any)
	first := meds[0].(map[string]any)
	if rec.Code != 200 || len(meds) != 6 || first["name"] != "Paracetamol syrup" || first["strength"] != "120 mg / 5 mL" || first["detail"] != "5 mL, 3 times a day, after meals" ||
		first["since"] != "2026-12-02" || first["ends_on"] != "2026-12-05" || first["badge"] != "new" || first["prescription_id"] != ids[2] || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("medications: %d %s", rec.Code, rec.Body)
	}
	if rec := e.handler("POST", "/api/v1/prescriptions/"+ids[2]+"/void", doc, `{"reason":"Wrong dose written"}`); rec.Code != 200 {
		t.Fatalf("void: %d %s", rec.Code, rec.Body)
	} else if m := decode(t, rec); m["status"] != "void" || m["void_reason"] != "Wrong dose written" || m["voided_at"] == nil || len(m["status_history"].([]any)) != 2 {
		t.Errorf("void body: %v", m)
	}
	if meds := decode(t, e.handler("GET", "/api/v1/patients/"+patKen+"/medications", doc, ""))["data"].([]any); len(meds) != 4 {
		t.Errorf("a void prescription drops out of the medicines: %d", len(meds))
	}
	if rec := e.handler("GET", "/api/v1/patients/"+patBob+"/medications", doc, ""); rec.Code != 404 {
		t.Errorf("patient of another facility: %d", rec.Code)
	}
	if rec := e.handler("POST", "/api/v1/prescriptions/"+draft+"/void", doc, `{"reason":"x"}`); rec.Code != 409 {
		t.Errorf("void draft: %d", rec.Code)
	} else if code, _ := errOf(t, rec); code != "rx_not_signed" {
		t.Errorf("code %s", code)
	}
	e.store.SetStatus(ids[0], "preparing")
	if code, _ := errOf(t, e.handler("POST", "/api/v1/prescriptions/"+ids[0]+"/void", doc, `{"reason":"x"}`)); code != "rx_in_preparation" {
		t.Errorf("preparing: %s", code)
	}
	e.store.SetStatus(ids[0], "collected")
	if code, _ := errOf(t, e.handler("POST", "/api/v1/prescriptions/"+ids[0]+"/void", doc, `{"reason":"x"}`)); code != "rx_collected" {
		t.Errorf("collected: %s", code)
	}
	if code, details := errOf(t, e.handler("POST", "/api/v1/prescriptions/"+ids[1]+"/void", doc, `{"reason":""}`)); code != "invalid_request" || details["reason"] == nil {
		t.Errorf("reason: %s %v", code, details)
	}
}
