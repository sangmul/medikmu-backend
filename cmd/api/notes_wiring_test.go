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
	patientshttp "github.com/sangmul/medikmu-backend/internal/patients/http"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	recordshttp "github.com/sangmul/medikmu-backend/internal/records/http"
)

// TestNotesEndToEnd wires notes as main does: the real doctors service gives the default specialty, the real
// appointments service moves the visit to done when the note is signed and answers the chart's open visit.
func TestNotesEndToEnd(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	principals := map[string]authctx.Principal{}
	verify := func(token string) (authctx.Principal, error) {
		if p, ok := principals[token]; ok {
			return p, nil
		}
		return authctx.Principal{}, fmt.Errorf("unknown token")
	}
	stack := newClinicalStack(pool, audit.NewPostgres(pool), nil)
	srv := httpx.NewRouter(config.Config{},
		appointmentshttp.New(stack.appointments, verify).Mount,
		appointmentshttp.NewVisits(stack.appointments, verify).Mount,
		patientshttp.New(stack.patients, verify).Mount,
		recordshttp.New(stack.records, verify).Mount)

	var facA, facB string
	if err := pool.QueryRow(ctx, `INSERT INTO facilities (name, kind) VALUES ('Klinik A', 'clinic') RETURNING id::text`).Scan(&facA); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO facilities (name, kind) VALUES ('Klinik B', 'clinic') RETURNING id::text`).Scan(&facB); err != nil {
		t.Fatal(err)
	}
	login := func(email, facility, role, name string) (string, string) {
		var id string
		if err := pool.QueryRow(ctx, `INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', $2) RETURNING id::text`, email, name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, $3)`, id, facility, role); err != nil {
			t.Fatal(err)
		}
		principals["token-"+email] = authctx.Principal{UserID: id, FacilityID: facility, Role: role}
		return id, "token-" + email
	}
	docID, doc := login("anindya@a.test", facA, "doctor", "dr. Anindya Prameswari, Sp.A")
	_, doc2 := login("budi@a.test", facA, "doctor", "dr. Budi")
	_, front := login("rina@a.test", facA, "staff", "Rina")
	_, nurse := login("dewi@a.test", facA, "nurse", "Nurse Dewi")
	_, docB := login("dokb@b.test", facB, "doctor", "dr. B")
	if _, err := pool.Exec(ctx, `INSERT INTO doctor_profiles (facility_id, user_id, specialty) VALUES ($1, $2, 'pediatrics')`, facA, docID); err != nil {
		t.Fatal(err)
	}

	do := func(method, path, token, body string) (int, map[string]any) {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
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
	code, pbody := do("POST", "/api/v1/patients", front, `{"full_name":"Salsabila Nur","sex":"F","birth_date":"2024-07-14","phone":"0812-3456-7890","payment_type":"bpjs","bpjs_number":"0001234567890","consent":true,"guardian_name":"Ibu Retno","guardian_relation":"mother","allergies":["Penicillin"]}`)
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
	if code, body := do("POST", "/api/v1/patients/"+patID+"/diagnoses", doc, fmt.Sprintf(`{"visit_id":"%s","code":"J06.9","title":"Acute URI","kind":"primary"}`, visit)); code != 201 {
		t.Fatalf("diagnosis: %d %v", code, body)
	}

	// Default specialty from the doctor's profile (real doctors service).
	code, rec := do("POST", "/api/v1/patients/"+patID+"/records", doc, fmt.Sprintf(`{"visit_id":"%s","sections":{"s":"No fever","p":"Observe"}}`, visit))
	if code != 201 || rec["specialty"] != "pediatrics" {
		t.Fatalf("create: %d %v", code, rec)
	}
	recID := rec["id"].(string)
	if code, body := do("POST", "/api/v1/patients/"+patID+"/records", doc2, fmt.Sprintf(`{"visit_id":"%s"}`, visit)); code != 409 || errCode(body) != "record_exists" {
		t.Fatalf("second record: %d %v", code, body)
	}

	// Chart summary: patient, allergy alert, open visit, vitals, diagnosis, recent visit; labs and meds have no source yet.
	code, chart := do("GET", "/api/v1/patients/"+patID+"/chart-summary", doc, "")
	if code != 200 {
		t.Fatalf("chart: %d %v", code, chart)
	}
	p := chart["patient"].(map[string]any)
	ov, _ := chart["open_visit"].(map[string]any)
	lv, _ := chart["latest_vitals"].(map[string]any)
	if p["mrn"] == "" || p["bpjs_number"] != "0001234567890" || p["guardian_name"] != "Ibu Retno" || p["birth_date"] != "2024-07-14" ||
		len(chart["alerts"].([]any)) != 1 || ov["visit_id"] != visit || ov["status"] != "waiting" ||
		lv["weight_kg"] != 11.8 || lv["measured_by"] != "Nurse Dewi" ||
		len(chart["active_diagnoses"].([]any)) != 1 || len(chart["recent_visits"].([]any)) != 1 ||
		chart["recent_visits"].([]any)[0].(map[string]any)["title"] != "Acute URI" || chart["immunizations"] != nil {
		t.Fatalf("chart body: %v", chart)
	}
	if code, _ := do("GET", "/api/v1/patients/"+patID+"/chart-summary", docB, ""); code != 404 {
		t.Fatalf("facility B chart: %d", code)
	}

	// The record screen: vitals and diagnoses of the visit in one read.
	code, view := do("GET", "/api/v1/records/"+recID, doc2, "")
	if code != 200 || view["vitals"].(map[string]any)["weight_kg"] != 11.8 || len(view["diagnoses"].([]any)) != 1 {
		t.Fatalf("get: %d %v", code, view)
	}

	// Sign and close: the note is signed and the visit moves to done through the appointments service.
	if code, body := do("POST", "/api/v1/records/"+recID+"/sign", doc2, `{"version":1}`); code != 403 || errCode(body) != "not_record_author" {
		t.Fatalf("sign by another doctor: %d %v", code, body)
	}
	code, signed := do("POST", "/api/v1/records/"+recID+"/sign", doc, `{"version":1,"complete_visit":true}`)
	if code != 200 || signed["status"] != "signed" || signed["version"] != float64(2) {
		t.Fatalf("sign: %d %v", code, signed)
	}
	a, err := stack.appointments.Visit(ctx, facA, visit)
	if err != nil || a.Status != "done" {
		t.Fatalf("visit after sign: %q %v", a.Status, err)
	}
	if code, again := do("POST", "/api/v1/records/"+recID+"/sign", doc, `{"version":1}`); code != 200 || again["version"] != float64(2) {
		t.Fatalf("repeat sign: %d %v", code, again)
	}
	if code, body := do("PATCH", "/api/v1/records/"+recID, doc, `{"version":2,"sections":{"s":"x"}}`); code != 409 || errCode(body) != "record_signed" {
		t.Fatalf("patch signed: %d %v", code, body)
	}
	if code, _ := do("POST", "/api/v1/records/"+recID+"/addenda", doc2, `{"text":"Parent called: no reaction."}`); code != 201 {
		t.Fatalf("addendum: %d", code)
	}
	if code, c := do("GET", "/api/v1/patients/"+patID+"/chart-summary", doc, ""); code != 200 || c["open_visit"] != nil {
		t.Fatalf("chart after the visit is done: %d %v", code, c["open_visit"])
	}

	// Every note access left an audit row with ids only.
	var n int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM audit_logs WHERE facility_id = $1 AND patient_id = $2
		  AND action IN ('record.create','record.read','record.sign','record.addendum','record.chart_read')`, facA, patID).Scan(&n); err != nil || n < 5 {
		t.Fatalf("audit rows: %d %v", n, err)
	}
	var leaked int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE action LIKE 'record.%' AND (metadata::text ILIKE '%fever%' OR metadata::text ILIKE '%Observe%' OR metadata::text ILIKE '%reaction%')`).Scan(&leaked); err != nil || leaked != 0 {
		t.Fatalf("note text in audit metadata: %d %v", leaked, err)
	}
}
