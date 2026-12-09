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

	appointmentsdomain "github.com/sangmul/medikmu-backend/internal/appointments/domain"
	appointmentshttp "github.com/sangmul/medikmu-backend/internal/appointments/http"
	appointmentsservice "github.com/sangmul/medikmu-backend/internal/appointments/service"
	patientshttp "github.com/sangmul/medikmu-backend/internal/patients/http"
	patientsservice "github.com/sangmul/medikmu-backend/internal/patients/service"
	patientsstore "github.com/sangmul/medikmu-backend/internal/patients/store"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// TestVisitsEndToEnd runs the day-of-visit workflow through the real router, services and Postgres stores as main
// wires them: a patient-app booking is checked in with a freshly registered patient, called, completed, shows on the
// board without any full name, and two simultaneous check-ins give one 200 and one 409.
func TestVisitsEndToEnd(t *testing.T) {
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
	sch := newScheduling(pool, au, nil, nil)
	patientsSvc := patientsservice.New(patientsstore.New(pool), au, patientsservice.WithVisits(patientVisits{sch.appointments}))
	srv := httpx.NewRouter(config.Config{},
		appointmentshttp.New(sch.appointments, verify).Mount,
		appointmentshttp.NewVisits(sch.appointments, verify).Mount,
		patientshttp.New(patientsSvc, verify).Mount)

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
	_, front := login("rina@a.test", facA, "staff", "Rina")
	_, nurse := login("dewi@a.test", facA, "nurse", "Dewi")
	_, adminB := login("admin@b.test", facB, "admin", "Admin B")

	do := func(method, path, token, body string, headers ...string) (int, map[string]any, *httptest.ResponseRecorder) {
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
		return rec.Code, m, rec
	}

	// A booking from the patient app: no patients row yet, only the requested_patient snapshot.
	start := time.Now().UTC().Add(20 * time.Minute).Truncate(time.Minute)
	res, err := sch.appointments.Book(ctx, bookInput(facA, docID, start))
	if err != nil {
		t.Fatalf("book: %v", err)
	}
	id := res.Appointment.ID
	date := res.Appointment.Date

	code, list, _ := do("GET", "/api/v1/visits?date="+date, front, "")
	if code != 200 || len(list["data"].([]any)) != 1 {
		t.Fatalf("list: %d %v", code, list)
	}
	if v := list["data"].([]any)[0].(map[string]any); v["status"] != "booked" || v["patient"] != nil || v["requested_patient"] == nil {
		t.Fatalf("visit: %v", v)
	}
	if code, body, _ := do("POST", "/api/v1/visits/"+id+"/check-in", front, `{}`); code != 422 || body["error"].(map[string]any)["code"] != "patient_required" {
		t.Fatalf("check-in without patient: %d %v", code, body)
	}
	// The front desk registers the patient and checks in with the id. Two simultaneous check-ins: one winner.
	code, pbody, _ := do("POST", "/api/v1/patients", front, `{"full_name":"Salsabila Nur","sex":"F","birth_date":"2024-07-14","phone":"0812-3456-7890","payment_type":"private","consent":true,"allergies":["Penicillin"],"guardian_name":"Ibu Nur","guardian_relation":"mother"}`)
	if code != 201 {
		t.Fatalf("patient: %d %v", code, pbody)
	}
	patID := pbody["id"].(string)
	codes := make([]int, 6)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i], _, _ = do("POST", "/api/v1/visits/"+id+"/check-in", front, fmt.Sprintf(`{"patient_id":"%s"}`, patID))
		}()
	}
	wg.Wait()
	ok, conflict := 0, 0
	for _, c := range codes {
		switch c {
		case http.StatusOK:
			ok++
		case http.StatusConflict:
			conflict++
		default:
			t.Errorf("unexpected status %d", c)
		}
	}
	if ok != 1 || conflict != len(codes)-1 {
		t.Fatalf("check-ins: %v", codes)
	}

	_, list, _ = do("GET", "/api/v1/visits?date="+date, nurse, "")
	v := list["data"].([]any)[0].(map[string]any)
	pat := v["patient"].(map[string]any)
	if v["status"] != "waiting" || pat["id"] != patID || pat["allergies"].([]any)[0] != "Penicillin" || v["wait_minutes"] == nil {
		t.Fatalf("after check-in: %v", v)
	}

	// Front desk cannot call; the doctor can; the board shows the short name only.
	if code, _, _ := do("POST", "/api/v1/visits/"+id+"/call", front, `{}`); code != 403 {
		t.Fatalf("front desk call: %d", code)
	}
	code, call, _ := do("POST", "/api/v1/visits/"+id+"/call", doc, `{}`)
	if code != 200 || call["status"] != "in_room" || call["call_seq"] != float64(1) || call["announcement"].(map[string]any)["short_name"] != "Salsabila N." {
		t.Fatalf("call: %d %v", code, call)
	}
	code, _, rec := do("GET", "/api/v1/queue/board", front, "")
	if code != 200 || strings.Contains(rec.Body.String(), "Salsabila Nur") || strings.Contains(rec.Body.String(), "RM-") {
		t.Fatalf("board: %d %s", code, rec.Body)
	}
	if code, _, _ = do("GET", "/api/v1/queue/board", front, "", "If-None-Match", rec.Header().Get("ETag")); code != 304 {
		t.Fatalf("board 304: %d", code)
	}

	// Complete, then the visit counts as the patient's last visit and cannot be changed any more.
	code, done, _ := do("POST", "/api/v1/visits/"+id+"/complete", doc, "")
	if code != 200 || done["status"] != "done" || done["completed_at"] == nil {
		t.Fatalf("complete: %d %v", code, done)
	}
	if code, _, _ := do("POST", "/api/v1/appointments/"+id+"/status", front, `{"status":"booked"}`); code != 409 {
		t.Fatalf("done is terminal: %d", code)
	}

	// Facility B sees nothing and changes nothing; the audit rows exist.
	for _, path := range []string{"/check-in", "/call", "/complete", "/back-from-lab"} {
		if code, _, _ := do("POST", "/api/v1/visits/"+id+path, adminB, `{}`); code != 404 {
			t.Errorf("facility B %s: %d", path, code)
		}
	}
	if code, l, _ := do("GET", "/api/v1/visits?date="+date, adminB, ""); code != 200 || len(l["data"].([]any)) != 0 {
		t.Errorf("facility B list: %d %v", code, l)
	}
	for _, action := range []string{"visit.check_in", "visit.call", "visit.complete"} {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE facility_id = $1 AND action = $2 AND resource_id = $3`, facA, action, id).Scan(&n); err != nil || n != 1 {
			t.Errorf("audit %s: %d rows (%v)", action, n, err)
		}
	}
}

// bookInput is a patient-app booking: a requested_patient snapshot and no patients row.
func bookInput(facilityID, doctorID string, start time.Time) appointmentsservice.BookInput {
	return appointmentsservice.BookInput{FacilityID: facilityID, ActorID: doctorID, DoctorID: doctorID, StartsAt: start, Minutes: 30,
		Source: appointmentsdomain.SourceBooking, Reason: "Routine vaccination",
		Requested: &appointmentsdomain.RequestedPatient{FullName: "Salsabila Nur", BirthDate: "2024-07-14", Sex: "F"}}
}
