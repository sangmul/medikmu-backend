package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	appointmentshttp "github.com/sangmul/medikmu-backend/internal/appointments/http"
	authservice "github.com/sangmul/medikmu-backend/internal/auth/service"
	authstore "github.com/sangmul/medikmu-backend/internal/auth/store"
	patientshttp "github.com/sangmul/medikmu-backend/internal/patients/http"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/idempotency"
	rxhttp "github.com/sangmul/medikmu-backend/internal/prescriptions/http"
	recordshttp "github.com/sangmul/medikmu-backend/internal/records/http"
)

// TestPrescriptionsEndToEnd wires prescriptions as main does: real appointments, patients, records and prescriptions on
// Postgres and the real auth service for the signing PIN. A prescription takes the measured weight, is signed with a
// single-use signing token (the token cannot be reused, a wrong PIN is refused), completes the visit through the
// appointments service, and then shows up in the chart summary (`current_medicines`), in the note's `prescription_ids`
// and in `GET /patients/{id}/medications`. A draft and a void prescription appear nowhere, another facility sees nothing,
// and every action left an audit row without medicine text.
func TestPrescriptionsEndToEnd(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	// The real auth service (on the same Postgres) owns the signing PIN.
	authSvc, err := authservice.New(authstore.New(pool), authservice.Config{JWTSecret: []byte("test-secret-test-secret-test-secret-123"), AccessTTL: time.Hour, RefreshTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	pair, err := authSvc.Register(ctx, authservice.RegisterInput{Email: "anindya@a.test", Password: "correct-horse", FullName: "dr. Anindya Prameswari, Sp.A"})
	if err != nil {
		t.Fatal(err)
	}
	docAuth, _ := authSvc.VerifyAccessToken(pair.AccessToken)
	docID := docAuth.UserID
	docPrincipal := authctx.Principal{UserID: docID, Role: "doctor"}

	principals := map[string]authctx.Principal{}
	verify := func(token string) (authctx.Principal, error) {
		if p, ok := principals[token]; ok {
			return p, nil
		}
		return authctx.Principal{}, fmt.Errorf("unknown token")
	}
	stack := newClinicalStack(pool, audit.NewPostgres(pool), nil)
	stack.rxSigner.auth = authSvc
	srv := httpx.NewRouter(config.Config{},
		appointmentshttp.New(stack.appointments, verify).Mount,
		appointmentshttp.NewVisits(stack.appointments, verify).Mount,
		patientshttp.New(stack.patients, verify).Mount,
		recordshttp.New(stack.records, verify).Mount,
		rxhttp.New(stack.rx, verify, rxhttp.WithIdempotency(idempotency.NewMemory())).Mount)

	var facA, facB string
	if err := pool.QueryRow(ctx, `INSERT INTO facilities (name, kind) VALUES ('Klinik A', 'clinic') RETURNING id::text`).Scan(&facA); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO facilities (name, kind) VALUES ('Klinik B', 'clinic') RETURNING id::text`).Scan(&facB); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, 'doctor')`, docID, facA); err != nil {
		t.Fatal(err)
	}
	docPrincipal.FacilityID = facA
	principals["token-doc"] = docPrincipal
	if err := authSvc.SetSigningPin(ctx, docPrincipal, "482916", "correct-horse"); err != nil {
		t.Fatalf("set signing pin: %v", err)
	}
	login := func(email, facility, role, name string) string {
		var id string
		if err := pool.QueryRow(ctx, `INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', $2) RETURNING id::text`, email, name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, $3)`, id, facility, role); err != nil {
			t.Fatal(err)
		}
		principals["token-"+email] = authctx.Principal{UserID: id, FacilityID: facility, Role: role}
		return "token-" + email
	}
	doc := "token-doc"
	front := login("rina@a.test", facA, "staff", "Rina")
	nurse := login("dewi@a.test", facA, "nurse", "Nurse Dewi")
	pharm := login("wulan@a.test", facA, "pharmacist", "apt. Wulan")
	docB := login("dokb@b.test", facB, "doctor", "dr. B")

	do := func(method, path, token, body string, headers ...string) (int, map[string]any) {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		for i := 0; i+1 < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		var m map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &m)
		return rec.Code, m
	}
	errCode := func(m map[string]any) string {
		e, _ := m["error"].(map[string]any)
		c, _ := e["code"].(string)
		return c
	}

	start := time.Now().UTC().Add(20 * time.Minute).Truncate(time.Minute)
	res, err := stack.appointments.Book(ctx, bookInput(facA, docID, start))
	if err != nil {
		t.Fatalf("book: %v", err)
	}
	visit := res.Appointment.ID
	code, pbody := do("POST", "/api/v1/patients", front, `{"full_name":"Salsabila Nur","sex":"F","birth_date":"2024-07-14","phone":"0812-3456-7890","payment_type":"private","consent":true,"guardian_name":"Ibu Retno","guardian_relation":"mother"}`)
	if code != 201 {
		t.Fatalf("patient: %d %v", code, pbody)
	}
	patID := pbody["id"].(string)
	if code, body := do("POST", "/api/v1/visits/"+visit+"/check-in", front, fmt.Sprintf(`{"patient_id":"%s"}`, patID)); code != 200 {
		t.Fatalf("check-in: %d %v", code, body)
	}
	if code, body := do("PUT", "/api/v1/visits/"+visit+"/vitals", nurse, `{"weight_kg":11.8,"temp_c":36.8}`); code != 201 {
		t.Fatalf("vitals: %d %v", code, body)
	}
	code, note := do("POST", "/api/v1/patients/"+patID+"/records", doc, fmt.Sprintf(`{"visit_id":"%s","specialty":"pediatrics","sections":{"s":"Cough"}}`, visit))
	if code != 201 {
		t.Fatalf("note: %d %v", code, note)
	}
	noteID := note["id"].(string)

	body := fmt.Sprintf(`{"patient_id":"%s","visit_id":"%s","items":[
	  {"medicine_code":"PARACETAMOL_SYR_120","name":"Paracetamol syrup","strength":"120 mg / 5 mL","dose":"5 mL","frequency":"3 times a day, after meals","doses_per_day":3,"duration":"3 days","quantity":"1 bottle (60 mL)"},
	  {"name":"Compound powder packets","dose":"1 packet","frequency":"3 times a day","duration":"3 days","quantity_count":10,
	   "compound":{"form":"powder_packets","ingredients":[{"name":"Dexamethasone","amount":"0.5"},{"name":"Ambroxol","amount":"5"}]}}]}`, patID, visit)

	// Roles: nurse and pharmacist have no access; a doctor of another facility cannot use this patient or visit.
	for _, tok := range []string{nurse, pharm} {
		if code, _ := do("POST", "/api/v1/prescriptions", tok, body); code != 403 {
			t.Fatalf("%s creates: %d", tok, code)
		}
		if code, _ := do("GET", "/api/v1/prescriptions", tok, ""); code != 403 {
			t.Fatalf("%s lists: %d", tok, code)
		}
	}
	if code, _ := do("POST", "/api/v1/prescriptions", docB, body); code != 404 {
		t.Fatalf("facility B creates for facility A's patient: %d", code)
	}

	// Draft: measured weight is filled in server side; the draft is invisible in the chart, the note and the medicines.
	code, rx := do("POST", "/api/v1/prescriptions", doc, body, "Idempotency-Key", "rx-1")
	if code != 201 || rx["status"] != "draft" || rx["number"] != nil || rx["weight_kg"] != 11.8 || rx["weight_source"] != "measured" {
		t.Fatalf("create: %d %v", code, rx)
	}
	rxID := rx["id"].(string)
	if _, again := do("POST", "/api/v1/prescriptions", doc, body, "Idempotency-Key", "rx-1"); again["id"] != rxID {
		t.Fatalf("idempotent replay: %v", again)
	}
	_, chart := do("GET", "/api/v1/patients/"+patID+"/chart-summary", doc, "")
	_, view := do("GET", "/api/v1/records/"+noteID, doc, "")
	_, meds := do("GET", "/api/v1/patients/"+patID+"/medications", doc, "")
	if len(chart["current_medicines"].([]any)) != 0 || len(view["prescription_ids"].([]any)) != 0 || len(meds["data"].([]any)) != 0 {
		t.Fatalf("a draft must not show: %v %v %v", chart["current_medicines"], view["prescription_ids"], meds["data"])
	}
	if code, _ := do("GET", "/api/v1/prescriptions/"+rxID, docB, ""); code != 404 {
		t.Fatalf("facility B reads: %d", code)
	}

	// Safety engine (#23) on the seeded reference data: the live check and signing are the same function. The weight
	// comes from the measured vitals (11.8 kg), so 750 mg three times a day is 190.7 mg/kg a day.
	overdose := `{"id":"x1","name":"Compound packets","dose":"1 packet","frequency":"3 times a day","duration":"3 days","quantity_count":10,
	  "compound":{"form":"powder_packets","ingredients":[{"agent_code":"PARACETAMOL","name":"Paracetamol","amount":"750"}]}}`
	code, chk := do("POST", "/api/v1/prescriptions/check", doc, fmt.Sprintf(`{"patient_id":"%s","items":[%s]}`, patID, overdose))
	issues, _ := chk["issues"].([]any)
	if code != 200 || chk["ok"] != false || len(issues) != 1 || issues[0].(map[string]any)["code"] != "max_dose_exceeded" ||
		issues[0].(map[string]any)["item_id"] != "x1" || !strings.Contains(issues[0].(map[string]any)["message"].(string), "190.7 mg/kg") {
		t.Fatalf("live check: %d %v", code, chk)
	}
	if code, _ := do("POST", "/api/v1/prescriptions/check", docB, fmt.Sprintf(`{"patient_id":"%s","items":[]}`, patID)); code != 404 {
		t.Fatalf("facility B checks facility A's patient: %d", code)
	}
	odBody := fmt.Sprintf(`{"patient_id":"%s","items":[%s]}`, patID, overdose)
	code, odRx := do("POST", "/api/v1/prescriptions", doc, odBody)
	if code != 201 {
		t.Fatalf("overdose draft: %d %v", code, odRx)
	}
	odID := odRx["id"].(string)
	if code, m := do("POST", "/api/v1/prescriptions/"+odID+"/sign", doc, `{"destination":{"kind":"paper"},"signing_pin":"482916"}`); code != 422 || errCode(m) != "safety_check_failed" {
		t.Fatalf("an overdose must not be signed: %d %v", code, m)
	}
	if code, _ := do("DELETE", "/api/v1/prescriptions/"+odID, doc, ""); code != 204 {
		t.Fatalf("delete overdose draft: %d", code)
	}
	code, form := do("GET", "/api/v1/formulary?q=cetirizine&patient_id="+patID, doc, "")
	if rows, _ := form["data"].([]any); code != 200 || len(rows) != 2 || rows[1].(map[string]any)["unsuitable"] == nil || rows[0].(map[string]any)["unsuitable"] != nil {
		t.Fatalf("formulary for a 2 year old: %d %v", code, form)
	}
	if code, ag := do("GET", "/api/v1/compound-agents", pharm, ""); code != 200 || len(ag["agents"].([]any)) != 9 || len(ag["forms"].([]any)) != 4 {
		t.Fatalf("compound agents: %d %v", code, ag)
	}
	if code, tp := do("GET", "/api/v1/prescription-templates", doc, ""); code != 200 || len(tp["data"].([]any)) != 4 {
		t.Fatalf("templates: %d %v", code, tp)
	}

	// Sign: a wrong PIN is refused, a token works once, and the visit is completed through the appointments service.
	signBody := func(extra string) string {
		return `{"destination":{"kind":"paper"},"complete_visit":true` + extra + `}`
	}
	if code, m := do("POST", "/api/v1/prescriptions/"+rxID+"/sign", doc, signBody(`,"signing_pin":"111112"`)); code != 403 || errCode(m) != "invalid_pin" {
		t.Fatalf("wrong pin: %d %v", code, m)
	}
	if code, m := do("POST", "/api/v1/prescriptions/"+rxID+"/sign", doc, signBody(``)); code != 403 || errCode(m) != "invalid_pin" {
		t.Fatalf("no pin: %d %v", code, m)
	}
	if code, m := do("POST", "/api/v1/prescriptions/"+rxID+"/sign", doc, `{"destination":{"kind":"pharmacy","pharmacy_id":"d2e3f4a5-b6c7-4d8e-9f0a-1b2c3d4e5f6a"},"signing_pin":"482916"}`); code != 422 || errCode(m) != "pharmacy_not_found" {
		t.Fatalf("pharmacy: %d %v", code, m)
	}
	token, _, err := authSvc.VerifySigningPinFor(ctx, docPrincipal, "482916")
	if err != nil {
		t.Fatal(err)
	}
	code, signed := do("POST", "/api/v1/prescriptions/"+rxID+"/sign", doc, signBody(`,"signing_token":"`+token+`"`))
	yy := time.Now().UTC().Format("06")
	if code != 200 || signed["status"] != "signed" || !strings.HasPrefix(signed["number"].(string), "RX-") || signed["safety"].(map[string]any)["ok"] != true {
		t.Fatalf("sign: %d %v (year %s)", code, signed, yy)
	}
	if a, err := stack.appointments.Visit(ctx, facA, visit); err != nil || a.Status != "done" {
		t.Fatalf("complete_visit: %q %v", a.Status, err)
	}
	if code, m := do("POST", "/api/v1/prescriptions/"+rxID+"/sign", doc, signBody(`,"signing_token":"`+token+`"`)); code != 409 && (code != 403 || errCode(m) != "invalid_pin") {
		t.Fatalf("a second sign request must be refused: %d %v", code, m)
	}
	if code, m := do("PUT", "/api/v1/prescriptions/"+rxID, doc, body); code != 409 || errCode(m) != "rx_signed" {
		t.Fatalf("edit signed: %d %v", code, m)
	}

	// Now the chart summary, the note and the medicines list show the prescription.
	_, chart = do("GET", "/api/v1/patients/"+patID+"/chart-summary", doc, "")
	cm := chart["current_medicines"].([]any)
	if len(cm) != 2 {
		t.Fatalf("current_medicines: %v", cm)
	}
	first := cm[0].(map[string]any)
	if first["name"] != "Paracetamol syrup" || first["strength"] != "120 mg / 5 mL" || first["detail"] != "5 mL, 3 times a day, after meals" || first["badge"] != "new" ||
		first["prescription_id"] != rxID || first["ends_on"] == nil || first["since"] == nil {
		t.Fatalf("medicine: %v", first)
	}
	_, view = do("GET", "/api/v1/records/"+noteID, doc, "")
	if ids := view["prescription_ids"].([]any); len(ids) != 1 || ids[0] != rxID {
		t.Fatalf("prescription_ids: %v", view["prescription_ids"])
	}
	code, meds = do("GET", "/api/v1/patients/"+patID+"/medications", doc, "")
	if code != 200 || len(meds["data"].([]any)) != 2 || meds["data"].([]any)[0].(map[string]any)["name"] != "Paracetamol syrup" {
		t.Fatalf("medications: %d %v", code, meds)
	}
	if code, _ := do("GET", "/api/v1/patients/"+patID+"/medications", docB, ""); code != 404 {
		t.Fatalf("facility B medications: %d", code)
	}
	code, list := do("GET", "/api/v1/prescriptions?patient_id="+patID+"&status=signed", doc, "")
	if rows := list["data"].([]any); code != 200 || len(rows) != 1 || rows[0].(map[string]any)["items_summary"] != "Paracetamol syrup, Compound powder packets" {
		t.Fatalf("list: %d %v", code, list)
	}

	// Frequently prescribed counts the doctor's own signed lines (the compound line is not a medicine to prescribe again);
	// another doctor and another facility see nothing.
	code, fq := do("GET", "/api/v1/prescriptions/frequent", doc, "")
	if rows, _ := fq["data"].([]any); code != 200 || len(rows) != 1 || rows[0].(map[string]any)["medicine_code"] != "PARACETAMOL_SYR_120" || rows[0].(map[string]any)["count"] != float64(1) {
		t.Fatalf("frequent: %d %v", code, fq)
	}
	if _, fb := do("GET", "/api/v1/prescriptions/frequent", docB, ""); len(fb["data"].([]any)) != 0 {
		t.Fatalf("facility B frequent: %v", fb)
	}

	// A void prescription leaves every list again.
	if code, m := do("POST", "/api/v1/prescriptions/"+rxID+"/void", doc, `{"reason":"Wrong dose written"}`); code != 200 || m["status"] != "void" {
		t.Fatalf("void: %d %v", code, m)
	}
	_, chart = do("GET", "/api/v1/patients/"+patID+"/chart-summary", doc, "")
	_, view = do("GET", "/api/v1/records/"+noteID, doc, "")
	if len(chart["current_medicines"].([]any)) != 0 || len(view["prescription_ids"].([]any)) != 0 {
		t.Fatalf("a void prescription must not show: %v %v", chart["current_medicines"], view["prescription_ids"])
	}

	// Audit: one row per action, ids only, never medicine text or the void reason.
	for _, action := range []string{"rx.create", "rx.sign", "rx.void", "medication.read", "rx.list"} {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE facility_id = $1 AND action = $2 AND actor_id = $3`, facA, action, docID).Scan(&n); err != nil || n < 1 {
			t.Errorf("audit %s: %d rows (%v)", action, n, err)
		}
	}
	var leaked int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE action LIKE 'rx.%' AND (metadata::text ILIKE '%Paracetamol%' OR metadata::text ILIKE '%Dexamethasone%' OR metadata::text ILIKE '%Ambroxol%' OR metadata::text ILIKE '%Wrong dose%' OR metadata::text ILIKE '%Salsabila%')`).Scan(&leaked); err != nil || leaked != 0 {
		t.Fatalf("medicine text in audit metadata: %d %v", leaked, err)
	}
	var other int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE facility_id = $1 AND action LIKE 'rx.%'`, facB).Scan(&other); err != nil || other != 0 {
		t.Fatalf("facility B audit rows: %d %v", other, err)
	}
}
