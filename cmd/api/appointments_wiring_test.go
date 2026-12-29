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
	patientsservice "github.com/sangmul/medikmu-backend/internal/patients/service"
	patientsstore "github.com/sangmul/medikmu-backend/internal/patients/store"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/idempotency"
	schedulehttp "github.com/sangmul/medikmu-backend/internal/schedule/http"
)

// TestAppointmentsEndToEnd wires schedule, appointments and patients exactly as main does (real Postgres stores, the
// adapters of scheduling.go, the idempotency middleware) and proves the integration: a booking removes its slot from
// the doctor's slot grid, leave and changed hours report the real affected visits, the patient list shows the next
// appointment, two parallel bookings of one slot give one 201 and one 409 slot_taken, and a retry with the same
// Idempotency-Key returns the same appointment.
func TestAppointmentsEndToEnd(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	principals := map[string]authctx.Principal{}
	verify := func(token string) (authctx.Principal, error) {
		if p, ok := principals[token]; ok {
			return p, nil
		}
		return authctx.Principal{}, fmt.Errorf("unknown token")
	}
	au := &audit.Memory{}
	sch := newScheduling(pool, au, nil, nil)
	patientsSvc := patientsservice.New(patientsstore.New(pool), au, patientsservice.WithVisits(patientVisits{sch.appointments}))
	srv := httpx.NewRouter(config.Config{},
		schedulehttp.New(sch.schedule, verify).Mount,
		appointmentshttp.New(sch.appointments, verify, appointmentshttp.WithIdempotency(idempotency.NewPostgres(pool))).Mount,
		patientshttp.New(patientsSvc, verify).Mount)

	var facA, facB string
	if err := pool.QueryRow(ctx, `INSERT INTO facilities (name, kind) VALUES ('Klinik A', 'clinic') RETURNING id::text`).Scan(&facA); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO facilities (name, kind) VALUES ('Klinik B', 'clinic') RETURNING id::text`).Scan(&facB); err != nil {
		t.Fatal(err)
	}
	login := func(email, facility, role string) (string, string) {
		var id string
		if err := pool.QueryRow(ctx, `INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', $2) RETURNING id::text`, email, email).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, $3)`, id, facility, role); err != nil {
			t.Fatal(err)
		}
		principals["token-"+email] = authctx.Principal{UserID: id, FacilityID: facility, Role: role}
		return id, "token-" + email
	}
	docID, doc := login("anindya@a.test", facA, "doctor")
	_, front := login("rina@a.test", facA, "staff")
	_, adminB := login("admin@b.test", facB, "admin")

	do := func(method, path, token, body string, headers ...string) (int, map[string]any, http.Header) {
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
		return rec.Code, m, rec.Header()
	}
	errCode := func(m map[string]any) string {
		e, _ := m["error"].(map[string]any)
		c, _ := e["code"].(string)
		return c
	}

	// Setup: Monday 08:00-12:00 hours and a patient.
	if code, body, _ := do("PUT", "/api/v1/doctors/"+docID+"/hours", doc, `{"hours":[{"weekday":1,"start_time":"08:00","end_time":"12:00","room":"Ruang 1"}]}`); code != 200 {
		t.Fatalf("hours: %d %v", code, body)
	}
	code, pbody, _ := do("POST", "/api/v1/patients", front, `{"full_name":"Kenzo Pratama","sex":"M","birth_date":"1990-03-09","phone":"0812-3456-7890","payment_type":"private","consent":true}`)
	if code != 201 {
		t.Fatalf("patient: %d %v", code, pbody)
	}
	patID := pbody["id"].(string)
	wib := time.FixedZone("WIB", 7*3600)
	monday := time.Now().In(wib).AddDate(0, 0, 2)
	for monday.Weekday() != time.Monday {
		monday = monday.AddDate(0, 0, 1)
	}
	date := monday.Format("2006-01-02")
	at := func(h, m int) string {
		return time.Date(monday.Year(), monday.Month(), monday.Day(), h, m, 0, 0, wib).UTC().Format(time.RFC3339)
	}
	slotCount := func() (free int, booked []string) {
		code, body, _ := do("GET", "/api/v1/doctors/"+docID+"/slots?date="+date, front, "")
		if code != 200 {
			t.Fatalf("slots: %d %v", code, body)
		}
		for _, s := range body["slots"].([]any) {
			sl := s.(map[string]any)
			if sl["available"] == true {
				free++
			} else if sl["reason"] == "booked" {
				booked = append(booked, sl["time"].(string))
			}
		}
		return free, booked
	}
	if free, _ := slotCount(); free != 8 {
		t.Fatalf("before booking: %d free slots", free)
	}

	// 1. Booking removes the slot from the grid (Busy) and the room is copied from the hours.
	reqBody := fmt.Sprintf(`{"doctor_id":"%s","patient_id":"%s","starts_at":"%s","minutes":30,"reason":"Check-up"}`, docID, patID, at(9, 0))
	code, created, _ := do("POST", "/api/v1/appointments", front, reqBody, "Idempotency-Key", "e2e-1")
	if code != 201 {
		t.Fatalf("book: %d %v", code, created)
	}
	appt := created["appointment"].(map[string]any)
	apptID := appt["id"].(string)
	if appt["room"] != "Ruang 1" || appt["date"] != date || appt["time"] != "09:00" {
		t.Fatalf("appointment: %v", appt)
	}
	if free, booked := slotCount(); free != 7 || len(booked) != 1 || booked[0] != "09:00" {
		t.Fatalf("after booking: free=%d booked=%v", free, booked)
	}
	_, av, _ := do("GET", "/api/v1/doctors/"+docID+"/availability?from="+date+"&to="+date, front, "")
	if day := av["days"].([]any)[0].(map[string]any); day["booked_slots"] != float64(1) || day["free_slots"] != float64(7) {
		t.Fatalf("availability: %v", day)
	}

	// 2. Retry with the same Idempotency-Key returns the same appointment; nothing is doubled.
	code, again, hdr := do("POST", "/api/v1/appointments", front, reqBody, "Idempotency-Key", "e2e-1")
	if code != 201 || again["appointment"].(map[string]any)["id"] != apptID || hdr.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("retry: %d %v %v", code, again, hdr)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM appointments WHERE facility_id = $1`, facA).Scan(&n); err != nil || n != 1 {
		t.Fatalf("rows after retry: %d %v", n, err)
	}
	var keys int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM idempotency_keys WHERE completed_at IS NOT NULL AND facility_id = $1`, facA).Scan(&keys); err != nil || keys != 1 {
		t.Fatalf("stored keys: %d %v", keys, err)
	}

	// 3. The patient list shows the next appointment (one batched lookup) and no last visit yet.
	code, list, _ := do("GET", "/api/v1/patients", front, "")
	row := list["data"].([]any)[0].(map[string]any)
	if code != 200 || row["next_appointment_at"] != at(9, 0) || row["last_visit_date"] != nil {
		t.Fatalf("patient list: %d %v", code, row)
	}

	// 4. Two parallel bookings of one slot: exactly one 201, the others 409 slot_taken (database exclusion constraint).
	const racers = 8
	codes := make([]int, racers)
	bodies := make([]map[string]any, racers)
	var wg sync.WaitGroup
	gate := make(chan struct{})
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-gate
			b := fmt.Sprintf(`{"doctor_id":"%s","patient_id":"%s","starts_at":"%s","minutes":30}`, docID, patID, at(10, 0))
			codes[i], bodies[i], _ = do("POST", "/api/v1/appointments", front, b, "Idempotency-Key", fmt.Sprintf("race-%d", i))
		}()
	}
	close(gate)
	wg.Wait()
	created201, taken := 0, 0
	for i, c := range codes {
		switch {
		case c == 201:
			created201++
		case c == 409 && errCode(bodies[i]) == "slot_taken":
			taken++
		default:
			t.Errorf("racer %d: %d %v", i, c, bodies[i])
		}
	}
	if created201 != 1 || taken != racers-1 {
		t.Fatalf("created %d, slot_taken %d", created201, taken)
	}

	// 5. Leave over the booked day reports the real affected visits; booking into it is refused.
	code, leave, _ := do("POST", "/api/v1/doctors/"+docID+"/leaves", doc, fmt.Sprintf(`{"from_date":"%s","to_date":"%s","type":"annual"}`, date, date))
	if code != 201 {
		t.Fatalf("leave: %d %v", code, leave)
	}
	affected := leave["affected_appointments"].([]any)
	if len(affected) != 2 {
		t.Fatalf("affected appointments: %v", affected)
	}
	first := affected[0].(map[string]any)
	if first["id"] != apptID || first["time"] != "09:00" || first["patient_name"] != "Kenzo Pratama" || first["status"] != "booked" {
		t.Fatalf("affected[0]: %v", first)
	}
	code, body, _ := do("POST", "/api/v1/appointments", front, fmt.Sprintf(`{"doctor_id":"%s","patient_id":"%s","starts_at":"%s","minutes":30}`, docID, patID, at(11, 0)))
	if code != 422 || errCode(body) != "doctor_on_leave" {
		t.Fatalf("book on leave: %d %v", code, body)
	}
	leaveID := leave["leave"].(map[string]any)["id"].(string)
	if code, _, _ := do("DELETE", "/api/v1/leaves/"+leaveID, doc, ""); code != 204 {
		t.Fatalf("delete leave: %d", code)
	}

	// 6. Saving hours that no longer cover the visits counts them as affected_appointments_count.
	code, hours, _ := do("PUT", "/api/v1/doctors/"+docID+"/hours", doc, `{"hours":[{"weekday":2,"start_time":"08:00","end_time":"12:00"}]}`)
	if code != 200 || hours["affected_appointments_count"] != float64(2) {
		t.Fatalf("hours change: %d %v", code, hours)
	}
	// A booking outside the (new) hours still succeeds, with the warning.
	code, body, _ = do("POST", "/api/v1/appointments", front, fmt.Sprintf(`{"doctor_id":"%s","patient_id":"%s","starts_at":"%s","minutes":30}`, docID, patID, at(14, 0)))
	if w, _ := body["warnings"].([]any); code != 201 || len(w) != 1 || w[0] != "outside_working_hours" {
		t.Fatalf("outside hours: %d %v", code, body)
	}

	// 7. Another facility sees nothing of this and cannot touch it.
	if code, _, _ := do("GET", "/api/v1/appointments/"+apptID, adminB, ""); code != 404 {
		t.Fatalf("B gets A's appointment: %d", code)
	}
	if code, _, _ := do("DELETE", "/api/v1/appointments/"+apptID, adminB, ""); code != 404 {
		t.Fatalf("B cancels A's appointment: %d", code)
	}
	code, bl, _ := do("GET", "/api/v1/appointments?from="+date+"&to="+date, adminB, "")
	if code != 200 || len(bl["data"].([]any)) != 0 {
		t.Fatalf("B list: %d %v", code, bl)
	}

	// 8. Cancel frees the slot again and clears the patient's next appointment of that booking.
	if code, _, _ := do("DELETE", "/api/v1/appointments/"+apptID+"?reason=changed%20mind", front, ""); code != 204 {
		t.Fatalf("cancel: %d", code)
	}
	do("PUT", "/api/v1/doctors/"+docID+"/hours", doc, `{"hours":[{"weekday":1,"start_time":"08:00","end_time":"12:00"}]}`)
	if _, booked := slotCount(); len(booked) != 1 || booked[0] != "10:00" {
		t.Fatalf("after cancel the 09:00 slot must be free again: booked=%v", booked)
	}
	code, d, _ := do("GET", "/api/v1/appointments/"+apptID, front, "")
	if code != 200 || d["status"] != "cancelled" || len(d["events"].([]any)) != 2 {
		t.Fatalf("detail: %d %v", code, d)
	}
	for _, want := range []string{"appointment.create", "appointment.cancel", "appointment.read"} {
		found := false
		for _, a := range au.Actions() {
			found = found || a == want
		}
		if !found {
			t.Errorf("missing audit action %s in %v", want, au.Actions())
		}
	}
}
