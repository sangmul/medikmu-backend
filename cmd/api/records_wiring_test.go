package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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

// TestRecordsEndToEnd runs vitals, diagnoses and the ICD-10 catalog through the real router, services and Postgres
// stores as main wires them (newClinicalStack), and proves the #14 follow-up: GET /visits shows the real vitals status
// through the appointments WithVisitExtras port while the lab counts stay 0/0.
func TestRecordsEndToEnd(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	principals := map[string]authctx.Principal{}
	verify := func(token string) (authctx.Principal, error) {
		if p, ok := principals[token]; ok {
			return p, nil
		}
		return authctx.Principal{}, fmt.Errorf("unknown token")
	}
	au := audit.NewPostgres(pool)
	stack := newClinicalStack(pool, au, nil)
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
	_, nurse := login("dewi@a.test", facA, "nurse", "Nurse Dewi")
	_, front := login("rina@a.test", facA, "staff", "Rina")
	_, docB := login("dokb@b.test", facB, "doctor", "dr. B")
	_, nurseB := login("nurseb@b.test", facB, "nurse", "Nurse B")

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

	// A patient-app booking has no patients row yet: vitals must wait for check-in.
	start := time.Now().UTC().Add(20 * time.Minute).Truncate(time.Minute)
	res, err := stack.appointments.Book(ctx, bookInput(facA, docID, start))
	if err != nil {
		t.Fatalf("book: %v", err)
	}
	id, date := res.Appointment.ID, res.Appointment.Date
	if code, body := do("PUT", "/api/v1/visits/"+id+"/vitals", nurse, `{"weight_kg":11.8}`); code != 409 || errCode(body) != "visit_no_patient" {
		t.Fatalf("vitals before check-in: %d %v", code, body)
	}
	code, pbody := do("POST", "/api/v1/patients", front, `{"full_name":"Salsabila Nur","sex":"F","birth_date":"2024-07-14","phone":"0812-3456-7890","payment_type":"private","consent":true,"guardian_name":"Ibu Nur","guardian_relation":"mother"}`)
	if code != 201 {
		t.Fatalf("patient: %d %v", code, pbody)
	}
	patID := pbody["id"].(string)
	if code, body := do("POST", "/api/v1/visits/"+id+"/check-in", front, fmt.Sprintf(`{"patient_id":"%s"}`, patID)); code != 200 {
		t.Fatalf("check-in: %d %v", code, body)
	}

	queue := func(token string) map[string]any {
		t.Helper()
		code, list := do("GET", "/api/v1/visits?date="+date, token, "")
		if code != 200 || len(list["data"].([]any)) != 1 {
			t.Fatalf("queue: %d %v", code, list)
		}
		return list["data"].([]any)[0].(map[string]any)
	}
	if v := queue(front)["vitals"].(map[string]any); v["recorded"] != false || v["weight_kg"] != nil {
		t.Fatalf("queue before vitals: %v", v)
	}

	// Vitals: the front desk cannot measure, another facility cannot even see the visit.
	body := `{"weight_kg":11.8,"height_cm":86,"temp_c":38.2,"hr_bpm":112,"spo2_pct":98,"bp_sys":98,"bp_dia":62}`
	if code, _ := do("PUT", "/api/v1/visits/"+id+"/vitals", front, body); code != 403 {
		t.Fatalf("front desk: %d", code)
	}
	if code, _ := do("PUT", "/api/v1/visits/"+id+"/vitals", nurseB, body); code != 404 {
		t.Fatalf("facility B: %d", code)
	}
	code, v := do("PUT", "/api/v1/visits/"+id+"/vitals", nurse, body)
	if code != 201 || v["patient_id"] != patID || v["flags"].(map[string]any)["temp"] != "high" || v["measured_by"].(map[string]any)["full_name"] != "Nurse Dewi" {
		t.Fatalf("put vitals: %d %v", code, v)
	}

	// The queue now shows the real vitals status; labs stay 0/0 until the labs module exists.
	row := queue(front)
	vb, lb := row["vitals"].(map[string]any), row["labs"].(map[string]any)
	if vb["recorded"] != true || vb["weight_kg"] != 11.8 || vb["measured_by"] != "Nurse Dewi" || vb["measured_at"] == nil || lb["pending"] != float64(0) || lb["total"] != float64(0) {
		t.Fatalf("queue after vitals: vitals=%v labs=%v", vb, lb)
	}
	// Facility B's queue does not see facility A's vitals (and has no visits at all).
	if code, l := do("GET", "/api/v1/visits?date="+date, nurseB, ""); code != 200 || len(l["data"].([]any)) != 0 {
		t.Fatalf("facility B queue: %d %v", code, l)
	}

	// A correction replaces the set (200) and the badge follows.
	if code, v := do("PUT", "/api/v1/visits/"+id+"/vitals", doc, `{"weight_kg":12}`); code != 200 || v["height_cm"] != nil {
		t.Fatalf("replace: %d %v", code, v)
	}
	if vb := queue(nurse)["vitals"].(map[string]any); vb["weight_kg"] != float64(12) || vb["measured_by"] != "dr. Anindya Prameswari, Sp.A" {
		t.Fatalf("queue after replace: %v", vb)
	}
	var history int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM visit_vitals_history WHERE appointment_id = $1 AND facility_id = $2`, id, facA).Scan(&history); err != nil || history != 1 {
		t.Fatalf("history rows: %d %v", history, err)
	}
	if code, h := do("GET", "/api/v1/patients/"+patID+"/vitals", doc, ""); code != 200 || len(h["data"].([]any)) != 1 || h["data"].([]any)[0].(map[string]any)["weight_kg"] != float64(12) {
		t.Fatalf("history: %d %v", code, h)
	}
	if code, _ := do("GET", "/api/v1/patients/"+patID+"/vitals", docB, ""); code != 404 {
		t.Fatalf("facility B reads A's patient vitals: %d", code)
	}

	// ICD-10 catalog from the migration seed, then diagnoses; two doctors racing for the primary: one 201, rest 409.
	if code, hits := do("GET", "/api/v1/icd10?q=j06", doc, ""); code != 200 || hits["data"].([]any)[0].(map[string]any)["code"] != "J06.0" {
		t.Fatalf("icd10 search: %d %v", code, hits)
	}
	dxBody := fmt.Sprintf(`{"visit_id":"%s","code":"J06.9","title":"Acute upper respiratory infection, unspecified","kind":"primary"}`, id)
	codes := make([]int, 6)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i], _ = do("POST", "/api/v1/patients/"+patID+"/diagnoses", doc, dxBody)
		}()
	}
	wg.Wait()
	created, conflicts := 0, 0
	for _, c := range codes {
		switch c {
		case http.StatusCreated:
			created++
		case http.StatusConflict:
			conflicts++
		default:
			t.Errorf("unexpected status %d", c)
		}
	}
	if created != 1 || conflicts != len(codes)-1 {
		t.Fatalf("primary race: %v", codes)
	}
	if code, body := do("POST", "/api/v1/patients/"+patID+"/diagnoses", doc, `{"title":"x","code":"Z99.9"}`); code != 422 || errCode(body) != "unknown_icd10" {
		t.Fatalf("unknown code: %d %v", code, body)
	}
	if code, _ := do("POST", "/api/v1/patients/"+patID+"/diagnoses", nurse, `{"title":"x"}`); code != 403 {
		t.Fatalf("nurse create: %d", code)
	}
	if code, _ := do("POST", "/api/v1/patients/"+patID+"/diagnoses", docB, `{"title":"x"}`); code != 404 {
		t.Fatalf("facility B create: %d", code)
	}
	code, list := do("GET", "/api/v1/patients/"+patID+"/diagnoses", nurse, "")
	if code != 200 || len(list["data"].([]any)) != 1 {
		t.Fatalf("diagnoses: %d %v", code, list)
	}
	dxID := list["data"].([]any)[0].(map[string]any)["id"].(string)
	if code, _ := do("DELETE", "/api/v1/diagnoses/"+dxID+"?reason=duplicate", doc, ""); code != 204 {
		t.Fatalf("remove: %d", code)
	}
	if code, list := do("GET", "/api/v1/patients/"+patID+"/diagnoses", doc, ""); code != 200 || len(list["data"].([]any)) != 0 {
		t.Fatalf("removed entry listed: %d %v", code, list)
	}

	// Once the visit is done the vitals are closed (an amendment would be needed).
	if code, _ := do("POST", "/api/v1/visits/"+id+"/call", doc, `{}`); code != 200 {
		t.Fatalf("call: %d", code)
	}
	if code, _ := do("POST", "/api/v1/visits/"+id+"/complete", doc, ""); code != 200 {
		t.Fatalf("complete: %d", code)
	}
	if code, body := do("PUT", "/api/v1/visits/"+id+"/vitals", nurse, `{"weight_kg":13}`); code != 409 || errCode(body) != "visit_closed" {
		t.Fatalf("vitals on a done visit: %d %v", code, body)
	}

	// Audit rows for every read and write, with the patient id and no clinical values.
	for action, want := range map[string]int{"vitals.write": 2, "diagnosis.create": 1, "diagnosis.read": 2, "diagnosis.remove": 1, "vitals.read": 1} {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE facility_id = $1 AND action = $2 AND patient_id = $3`, facA, action, patID).Scan(&n); err != nil || n != want {
			t.Errorf("audit %s: %d rows, want %d (%v)", action, n, want, err)
		}
	}
	var leaked int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE (action LIKE 'vitals.%' OR action LIKE 'diagnosis.%')
		AND (metadata::text ~* '(J06|weight|11\.8|infection)')`).Scan(&leaked); err != nil || leaked != 0 {
		t.Errorf("clinical values in audit metadata: %d %v", leaked, err)
	}
}
