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
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// TestAppointmentRequestsEndToEnd runs a request through the real router, service, Postgres store and audit log as
// main wires them: the patient app's CreateRequest, the staff list, a decline, two simultaneous approvals (one wins,
// one 409), the appointment on the calendar, the audit rows without PII, and the expiry job.
func TestAppointmentRequestsEndToEnd(t *testing.T) {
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
	srv := httpx.NewRouter(config.Config{},
		appointmentshttp.New(sch.appointments, verify).Mount,
		appointmentshttp.NewRequests(sch.appointments, verify).Mount)

	var fac, other string
	if err := pool.QueryRow(ctx, `INSERT INTO facilities (name, kind) VALUES ('Klinik A', 'clinic') RETURNING id::text`).Scan(&fac); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO facilities (name, kind) VALUES ('Klinik B', 'clinic') RETURNING id::text`).Scan(&other); err != nil {
		t.Fatal(err)
	}
	login := func(email, facility, role string) (string, string) {
		var id string
		if err := pool.QueryRow(ctx, `INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', $2) RETURNING id::text`, email, email).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if facility != "" {
			if _, err := pool.Exec(ctx, `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, $3)`, id, facility, role); err != nil {
				t.Fatal(err)
			}
		}
		principals["token-"+email] = authctx.Principal{UserID: id, FacilityID: facility, Role: role}
		return id, "token-" + email
	}
	docID, _ := login("dok@a.test", fac, "doctor")
	_, front := login("rina@a.test", fac, "staff")
	_, front2 := login("rani@a.test", fac, "staff")
	_, adminB := login("admin@b.test", other, "admin")
	parentID, _ := login("ibu@example.test", "", "")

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
	newReq := func(preferred time.Time) appointmentsdomain.Request {
		r, err := sch.appointments.CreateRequest(ctx, appointmentsservice.CreateRequestInput{
			FacilityID: fac, ActorID: parentID, DoctorID: docID, PreferredStartsAt: preferred, WhyRequest: appointmentsdomain.WhyNewPatient,
			Requested: appointmentsdomain.RequestedPatient{FullName: "Bayu Kurniawan", BirthDate: "2022-04-18", Sex: "M"},
			Reason:    "Fever", ContactPhone: "+6281233445566",
		})
		if err != nil {
			t.Fatalf("create request: %v", err)
		}
		return r
	}

	preferred := time.Now().UTC().Add(48 * time.Hour).Truncate(time.Minute)
	toDecline, toApprove := newReq(preferred), newReq(preferred.Add(time.Hour))

	code, list := do("GET", "/api/v1/appointment-requests", front, "")
	if code != 200 || list["pending_total"] != float64(2) || len(list["data"].([]any)) != 2 {
		t.Fatalf("list: %d %v", code, list)
	}
	if code, _ := do("GET", "/api/v1/appointment-requests", adminB, ""); code != 200 {
		t.Fatalf("facility B list: %d", code)
	} else if _, m := do("GET", "/api/v1/appointment-requests", adminB, ""); m["pending_total"] != float64(0) {
		t.Fatalf("facility B sees requests of A: %v", m)
	}
	if code, _ := do("POST", "/api/v1/appointment-requests/"+toApprove.ID+"/approve", adminB, ""); code != 404 {
		t.Fatalf("approve from another facility: %d", code)
	}

	if code, m := do("POST", "/api/v1/appointment-requests/"+toDecline.ID+"/decline", front, `{"reason":"Doctor is not available that day."}`); code != 200 || m["status"] != "declined" {
		t.Fatalf("decline: %d %v", code, m)
	}

	codes := make([]int, 6)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tok := front
			if i%2 == 1 {
				tok = front2
			}
			codes[i], _ = do("POST", "/api/v1/appointment-requests/"+toApprove.ID+"/approve", tok, "")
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
		t.Fatalf("approvals: %v", codes)
	}
	var appts int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM appointments WHERE facility_id = $1 AND source = 'request'`, fac).Scan(&appts); err != nil || appts != 1 {
		t.Fatalf("appointments: %d %v", appts, err)
	}

	// Audit rows exist and hold no PII.
	rows, err := pool.Query(ctx, `SELECT action, metadata::text FROM audit_logs WHERE action LIKE 'appointment_request.%' OR action = 'appointment.create'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := map[string]int{}
	for rows.Next() {
		var action, meta string
		if err := rows.Scan(&action, &meta); err != nil {
			t.Fatal(err)
		}
		seen[action]++
		if strings.Contains(meta, "Bayu") || strings.Contains(meta, "+62812") || strings.Contains(meta, "available") {
			t.Errorf("%s audit row holds PII: %s", action, meta)
		}
	}
	for action, want := range map[string]int{"appointment_request.create": 2, "appointment_request.approve": 1, "appointment_request.decline": 1, "appointment.create": 1, "appointment_request.list": 3} {
		if seen[action] < want {
			t.Errorf("audit %s: %d rows, want at least %d (all: %v)", action, seen[action], want, seen)
		}
	}

	// Expiry job body: a pending request whose preferred time has passed becomes expired.
	stale := newReq(time.Now().UTC().Add(time.Hour))
	if _, err := pool.Exec(ctx, `UPDATE appointment_requests SET preferred_starts_at = now() - interval '1 hour' WHERE id = $1`, stale.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := sch.appointments.ExpireRequests(ctx); err != nil || n != 1 {
		t.Fatalf("expire: %d %v", n, err)
	}
	if code, m := do("POST", "/api/v1/appointment-requests/"+stale.ID+"/approve", front, ""); code != 409 || m["error"].(map[string]any)["code"] != "request_resolved" {
		t.Fatalf("approve expired: %d %v", code, m)
	}
}
