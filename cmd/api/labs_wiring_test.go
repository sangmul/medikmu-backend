package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	appointmentshttp "github.com/sangmul/medikmu-backend/internal/appointments/http"
	labshttp "github.com/sangmul/medikmu-backend/internal/labs/http"
	patientshttp "github.com/sangmul/medikmu-backend/internal/patients/http"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/idempotency"
	recordshttp "github.com/sangmul/medikmu-backend/internal/records/http"
)

// TestLabsEndToEnd wires labs as main does: the real appointments service holds the visit at the lab and releases it,
// GET /visits shows the order counts, the visit note links the order, and facility B sees nothing of it.
func TestLabsEndToEnd(t *testing.T) {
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
		recordshttp.New(stack.records, verify).Mount,
		labshttp.New(stack.labs, verify, labshttp.WithIdempotency(idempotency.NewMemory())).Mount)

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
	_, nurseB := login("nb@b.test", facB, "nurse", "Nurse B")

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

	start := time.Now().UTC().Add(20 * time.Minute).Truncate(time.Minute)
	res, err := stack.appointments.Book(ctx, bookInput(facA, docID, start))
	if err != nil {
		t.Fatalf("book: %v", err)
	}
	visit, date := res.Appointment.ID, res.Appointment.Date
	code, pbody := do("POST", "/api/v1/patients", front, `{"full_name":"Salsabila Nur","sex":"F","birth_date":"2024-07-14","phone":"0812-3456-7890","payment_type":"bpjs","bpjs_number":"0001234567890","consent":true,"guardian_name":"Ibu Retno","guardian_relation":"mother"}`)
	if code != 201 {
		t.Fatalf("patient: %d %v", code, pbody)
	}
	patID := pbody["id"].(string)
	if code, body := do("POST", "/api/v1/visits/"+visit+"/check-in", front, fmt.Sprintf(`{"patient_id":"%s"}`, patID)); code != 200 {
		t.Fatalf("check-in: %d %v", code, body)
	}
	if code, body := do("POST", "/api/v1/visits/"+visit+"/call", doc, ``); code != 200 {
		t.Fatalf("call: %d %v", code, body)
	}
	visitStatus := func() (string, map[string]any) {
		code, list := do("GET", "/api/v1/visits?date="+date, doc, "")
		rows, _ := list["data"].([]any)
		if code != 200 || len(rows) != 1 {
			t.Fatalf("visits: %d %v", code, list)
		}
		v := rows[0].(map[string]any)
		return v["status"].(string), v["labs"].(map[string]any)
	}
	if st, labs := visitStatus(); st != "in_room" || labs["pending"] != float64(0) || labs["total"] != float64(0) {
		t.Fatalf("before the order: %s %v", st, labs)
	}

	// An internal waiting order holds the visit at the lab through the real appointments service.
	order := fmt.Sprintf(`{"patient_id":"%s","visit_id":"%s","tests":["CBC","CRP"],"priority":"urgent","destination":"internal","wait_for_visit":true,"reason":"Mild anemia"}`, patID, visit)
	for name, tok := range map[string]string{"nurse": nurse, "staff": front} {
		if code, _ := do("POST", "/api/v1/lab-orders", tok, order); code != 403 {
			t.Fatalf("%s orders: %d", name, code)
		}
	}
	// A colleague's visit is not held: the order is placed without the wait and with a warning.
	code, o := do("POST", "/api/v1/lab-orders", doc2, order)
	if w, _ := o["warnings"].([]any); code != 201 || o["wait_for_visit"] != false || len(w) != 1 || w[0] != "visit_not_in_room" {
		t.Fatalf("colleague's order: %d %v", code, o)
	}
	if st, _ := visitStatus(); st != "in_room" {
		t.Fatalf("colleague's order moved the visit: %s", st)
	}
	if code, c := do("POST", "/api/v1/lab-orders/"+o["id"].(string)+"/cancel", doc2, `{}`); code != 200 || c["status"] != "cancelled" {
		t.Fatalf("cancel colleague's order: %d %v", code, c)
	}

	code, o = do("POST", "/api/v1/lab-orders", doc, order)
	if code != 201 || o["wait_for_visit"] != true || len(o["warnings"].([]any)) != 0 || len(o["items"].([]any)) != 2 {
		t.Fatalf("order: %d %v", code, o)
	}
	orderID := o["id"].(string)
	items := o["items"].([]any)
	if items[0].(map[string]any)["bpjs_covered"] != true || items[0].(map[string]any)["status"] != "waiting_for_sample" {
		t.Errorf("items: %v", items)
	}
	st, labs := visitStatus()
	if st != "at_lab" || labs["pending"] != float64(1) || labs["total"] != float64(1) {
		t.Fatalf("GET /visits after the order: %s %v (the cancelled order must not count)", st, labs)
	}
	// The chart's open visit counts the waiting order.
	if code, chart := do("GET", "/api/v1/patients/"+patID+"/chart-summary", doc, ""); code != 200 || chart["open_visit"].(map[string]any)["waiting_for_labs"] != float64(1) {
		t.Errorf("chart open visit: %d %v", code, chart["open_visit"])
	}
	// The visit note links the order.
	code, rec := do("POST", "/api/v1/patients/"+patID+"/records", doc, fmt.Sprintf(`{"visit_id":"%s","sections":{"cc":"Cough"}}`, visit))
	if code != 201 {
		t.Fatalf("record: %d %v", code, rec)
	}
	if code, view := do("GET", "/api/v1/records/"+rec["id"].(string), doc, ""); code != 200 {
		t.Fatalf("record view: %d", code)
	} else if ids, _ := view["lab_order_ids"].([]any); len(ids) != 1 || ids[0] != orderID {
		t.Fatalf("lab_order_ids: %v", view["lab_order_ids"])
	}

	// Facility isolation on every id.
	if code, _ := do("GET", "/api/v1/lab-orders/"+orderID, docB, ""); code != 404 {
		t.Errorf("B reads A's order: %d", code)
	}
	if code, body := do("POST", "/api/v1/lab-orders", docB, order); code != 404 {
		t.Errorf("B orders for A's patient and visit: %d %v", code, body)
	}
	if code, l := do("GET", "/api/v1/lab-orders", nurseB, ""); code != 200 || len(l["data"].([]any)) != 0 {
		t.Errorf("B lists: %d %v", code, l)
	}
	if code, _ := do("POST", "/api/v1/lab-orders/"+orderID+"/cancel", docB, `{}`); code != 404 {
		t.Errorf("B cancels A's order: %d", code)
	}

	// Cancelling returns the visit to the room and the counts drop.
	if code, c := do("POST", "/api/v1/lab-orders/"+orderID+"/cancel", doc, `{"reason":"Ordered for the wrong patient"}`); code != 200 || c["status"] != "cancelled" {
		t.Fatalf("cancel: %d %v", code, c)
	}
	if st, labs := visitStatus(); st != "in_room" || labs["total"] != float64(0) {
		t.Fatalf("after cancel: %s %v", st, labs)
	}

	// An outside lab order leaves the visit alone and still counts as pending on the queue.
	code, ext := do("POST", "/api/v1/lab-orders", doc, fmt.Sprintf(`{"patient_id":"%s","visit_id":"%s","tests":["DENGUE_NS1"],"priority":"routine","destination":"external","external_lab_name":"Prodia","wait_for_visit":true}`, patID, visit))
	if code != 201 || ext["wait_for_visit"] != false || ext["items"].([]any)[0].(map[string]any)["status"] != "sent_external" {
		t.Fatalf("external: %d %v", code, ext)
	}
	if st, labs := visitStatus(); st != "in_room" || labs["pending"] != float64(1) || labs["total"] != float64(1) {
		t.Fatalf("after the outside order: %s %v", st, labs)
	}

	// Two orders in parallel get distinct numbers (no deadlock, no duplicate).
	var wg sync.WaitGroup
	numbers := make([]string, 6)
	for i := range numbers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, b := do("POST", "/api/v1/lab-orders", doc, fmt.Sprintf(`{"patient_id":"%s","tests":["CRP"],"priority":"routine","destination":"internal"}`, patID))
			numbers[i], _ = b["order_number"].(string)
		}()
	}
	wg.Wait()
	seen := map[string]bool{}
	for _, n := range numbers {
		if n == "" || seen[n] {
			t.Fatalf("order numbers: %v", numbers)
		}
		seen[n] = true
	}

	// Audit rows hold ids and codes, never the reason text.
	var n, leaked int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE facility_id = $1 AND patient_id = $2 AND action IN ('lab.order.create','lab.order.cancel')`, facA, patID).Scan(&n); err != nil || n < 4 {
		t.Fatalf("audit rows: %d %v", n, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE action LIKE 'lab.%' AND (metadata::text ILIKE '%anemia%' OR metadata::text ILIKE '%wrong patient%')`).Scan(&leaked); err != nil || leaked != 0 {
		t.Fatalf("reason text in audit metadata: %d %v", leaked, err)
	}
}
