package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	appointmentshttp "github.com/sangmul/medikmu-backend/internal/appointments/http"
	filesdomain "github.com/sangmul/medikmu-backend/internal/files/domain"
	"github.com/sangmul/medikmu-backend/internal/files/filestest"
	filesservice "github.com/sangmul/medikmu-backend/internal/files/service"
	filesstore "github.com/sangmul/medikmu-backend/internal/files/store"
	labshttp "github.com/sangmul/medikmu-backend/internal/labs/http"
	patientshttp "github.com/sangmul/medikmu-backend/internal/patients/http"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/idempotency"
	recordshttp "github.com/sangmul/medikmu-backend/internal/records/http"
)

// TestLabResultsEndToEnd wires results as main does: real appointments, patients, records, files and labs services on
// Postgres. Entering the last held result brings the visit back from the lab (also when two nurses enter the last two
// at once), the order becomes completed, GET /visits and the chart show the lab state, lab:<analyte> trends and the
// latest-labs panel read the stored values, and an outside lab's document is readable by the facility's doctors only.
func TestLabResultsEndToEnd(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	principals := map[string]authctx.Principal{}
	verify := func(token string) (authctx.Principal, error) {
		if p, ok := principals[token]; ok {
			return p, nil
		}
		return authctx.Principal{}, fmt.Errorf("unknown token")
	}
	objects := filestest.NewObjects()
	filesSvc := filesservice.New(filesstore.New(pool), objects, audit.NewPostgres(pool))
	stack := newClinicalStack(pool, audit.NewPostgres(pool), filesSvc)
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
	_, front := login("rina@a.test", facA, "staff", "Rina")
	nurseID, nurse := login("dewi@a.test", facA, "nurse", "Nurse Dewi")
	_, nurse2 := login("sari@a.test", facA, "nurse", "Nurse Sari")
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
	code, pbody := do("POST", "/api/v1/patients", front, `{"full_name":"Salsabila Nur","sex":"F","birth_date":"2024-07-14","phone":"0812-3456-7890","payment_type":"private","consent":true,"guardian_name":"Ibu Retno","guardian_relation":"mother"}`)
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
	queue := func() (string, map[string]any) {
		t.Helper()
		code, list := do("GET", "/api/v1/visits?date="+date, doc, "")
		rows, _ := list["data"].([]any)
		if code != 200 || len(rows) != 1 {
			t.Fatalf("visits: %d %v", code, list)
		}
		v := rows[0].(map[string]any)
		return v["status"].(string), v["labs"].(map[string]any)
	}
	chart := func() map[string]any {
		t.Helper()
		code, c := do("GET", "/api/v1/patients/"+patID+"/chart-summary", doc, "")
		if code != 200 {
			t.Fatalf("chart: %d %v", code, c)
		}
		return c
	}

	// CBC and CRP held in the visit.
	code, o := do("POST", "/api/v1/lab-orders", doc, fmt.Sprintf(`{"patient_id":"%s","visit_id":"%s","tests":["CBC","CRP"],"priority":"routine","destination":"internal","wait_for_visit":true,"reason":"Mild anemia"}`, patID, visit))
	if code != 201 || o["wait_for_visit"] != true {
		t.Fatalf("order: %d %v", code, o)
	}
	orderID := o["id"].(string)
	ids := map[string]string{}
	for _, it := range o["items"].([]any) {
		m := it.(map[string]any)
		ids[m["test_code"].(string)] = m["result_id"].(string)
	}
	cbc, crp := "/api/v1/lab-results/"+ids["CBC"], "/api/v1/lab-results/"+ids["CRP"]
	if st, labs := queue(); st != "at_lab" || labs["pending"] != float64(1) || labs["total"] != float64(1) {
		t.Fatalf("queue after the order: %s %v", st, labs)
	}
	if c := chart(); c["pending_lab_results"] != float64(2) || len(c["recent_lab_results"].([]any)) != 0 || c["open_visit"].(map[string]any)["waiting_for_labs"] != float64(1) {
		t.Fatalf("chart after the order: %v %v", c["pending_lab_results"], c["recent_lab_results"])
	}
	// The worklist.
	if code, l := do("GET", "/api/v1/lab-results?status=pending", nurse, ""); code != 200 || len(l["data"].([]any)) != 2 || l["counts"].(map[string]any)["pending"] != float64(2) {
		t.Fatalf("worklist: %d %v", code, l)
	}
	if code, _ := do("GET", "/api/v1/lab-results", front, ""); code != 403 {
		t.Errorf("front desk lists results: %d", code)
	}

	// Roles and the client flag on the real stack.
	full := `{"values":[{"analyte_code":"HGB","value":10.1},{"analyte_code":"WBC","value":14.8},{"analyte_code":"PLT","value":312},{"analyte_code":"HCT","value":31}],"comment":"Mild anemia with raised white cells."}`
	if code, _ := do("PUT", cbc+"/result", doc, full); code != 403 {
		t.Errorf("doctor enters: %d", code)
	}
	if code, _ := do("PUT", cbc+"/result", front, full); code != 403 {
		t.Errorf("front desk enters an internal result: %d", code)
	}
	if code, _ := do("PUT", cbc+"/result", nurseB, full); code != 404 {
		t.Errorf("another facility's nurse enters: %d", code)
	}
	if code, _ := do("PUT", cbc+"/result", nurse, `{"values":[{"analyte_code":"HGB","value":10.1}],"flag":"normal"}`); code != 400 {
		t.Errorf("client flag: %d", code)
	}
	if code, e := do("PUT", cbc+"/result", nurse, `{"values":[{"analyte_code":"HGB","value":10.1}]}`); code != 422 || e["error"].(map[string]any)["code"] != "values_incomplete" {
		t.Errorf("incomplete: %d %v", code, e)
	}

	// The CBC arrives: flagged, but the visit stays at the lab while CRP is out.
	code, r := do("PUT", cbc+"/result", nurse, full)
	if code != 200 || r["flag"] != "abnormal" || r["status"] != "resulted" || r["collected_at"] == nil {
		t.Fatalf("enter cbc: %d %v", code, r)
	}
	flags := map[string]string{}
	for _, v := range r["values"].([]any) {
		m := v.(map[string]any)
		flags[m["analyte_code"].(string)] = m["flag"].(string)
	}
	if flags["HGB"] != "low" || flags["WBC"] != "high" || flags["PLT"] != "normal" || flags["HCT"] != "low" {
		t.Errorf("flags: %v", flags)
	}
	if st, labs := queue(); st != "at_lab" || labs["pending"] != float64(1) || labs["total"] != float64(1) {
		t.Fatalf("queue with CRP still out: %s %v", st, labs)
	}
	if _, o := do("GET", "/api/v1/lab-orders/"+orderID, doc, ""); o["status"] != "open" {
		t.Errorf("order %v with a test still out", o["status"])
	}
	// The last held result brings the visit back and completes the order.
	if code, r := do("PUT", crp+"/result", nurse2, `{"values":[{"analyte_code":"CRP","value":12}]}`); code != 200 || r["flag"] != "abnormal" {
		t.Fatalf("enter crp: %d %v", code, r)
	}
	if st, labs := queue(); st != "back_from_lab" || labs["pending"] != float64(0) || labs["total"] != float64(1) {
		t.Fatalf("queue after the last result: %s %v", st, labs)
	}
	if _, o := do("GET", "/api/v1/lab-orders/"+orderID, doc, ""); o["status"] != "completed" {
		t.Errorf("order %v, want completed", o["status"])
	}
	if code, l := do("GET", "/api/v1/lab-orders?status=completed&patient_id="+patID, doc, ""); code != 200 || len(l["data"].([]any)) != 1 {
		t.Errorf("completed orders: %d %v", code, l)
	}
	c := chart()
	recent := c["recent_lab_results"].([]any)
	if c["pending_lab_results"] != float64(0) || len(recent) != 2 || recent[0].(map[string]any)["test_code"] != "CRP" || recent[1].(map[string]any)["flag"] != "abnormal" ||
		recent[0].(map[string]any)["reviewed"] != false || recent[0].(map[string]any)["date"] == "" || c["open_visit"].(map[string]any)["waiting_for_labs"] != float64(0) {
		t.Errorf("chart after the results: pending %v recent %v", c["pending_lab_results"], recent)
	}

	// lab:<analyte> trend (records LabSeries) and the latest-labs panel (labs endpoint).
	code, tr := do("GET", "/api/v1/patients/"+patID+"/trends?metric=lab:hgb", doc, "")
	series := tr["series"].([]any)
	pts := series[0].(map[string]any)["points"].([]any)
	if code != 200 || tr["unit"] != "g/dL" || len(pts) != 1 || pts[0].(map[string]any)["value"] != 10.1 {
		t.Errorf("trend: %d %v", code, tr)
	}
	if code, tr := do("GET", "/api/v1/patients/"+patID+"/trends?metric=lab:hba1c", doc, ""); code != 200 || len(tr["series"].([]any)[0].(map[string]any)["points"].([]any)) != 0 {
		t.Errorf("an analyte without results: %d %v", code, tr)
	}
	if code, tr := do("GET", "/api/v1/patients/"+patID+"/trends?metric=lab:hgb", docB, ""); code != 404 {
		t.Errorf("another facility's trend: %d %v", code, tr)
	}
	code, lv := do("GET", "/api/v1/patients/"+patID+"/lab-values?latest=true", nurse, "")
	latest := lv["data"].([]any)
	if code != 200 || len(latest) != 5 || latest[0].(map[string]any)["analyte_code"] != "CRP" {
		t.Errorf("latest labs: %d %v", code, lv)
	}
	if code, _ := do("GET", "/api/v1/patients/"+patID+"/lab-values?latest=true", front, ""); code != 403 {
		t.Errorf("front desk reads lab values: %d", code)
	}

	// Review: doctor only, once.
	if code, _ := do("POST", cbc+"/review", nurse, `{}`); code != 403 {
		t.Errorf("nurse reviews: %d", code)
	}
	if code, _ := do("POST", cbc+"/review", docB, `{}`); code != 404 {
		t.Errorf("another facility reviews: %d", code)
	}
	if code, r := do("POST", cbc+"/review", doc, `{"interpretation":"Mild anemia, will recheck in 2 weeks. Start iron."}`); code != 200 || r["reviewed"] != true || r["reviewed_by"].(map[string]any)["id"] != docID {
		t.Fatalf("review: %d %v", code, r)
	}
	if code, e := do("POST", cbc+"/review", doc, `{}`); code != 409 || e["error"].(map[string]any)["code"] != "already_reviewed" {
		t.Errorf("review twice: %d %v", code, e)
	}
	if code, _ := do("PUT", cbc+"/result", nurse, full); code != 409 {
		t.Errorf("enter after review: %d", code)
	}
	if code, l := do("GET", "/api/v1/lab-results?status=reviewed", doc, ""); code != 200 || len(l["data"].([]any)) != 1 || l["counts"].(map[string]any)["to_review"] != float64(1) {
		t.Errorf("reviewed tab: %d %v", code, l)
	}
	if c := chart(); c["recent_lab_results"].([]any)[1].(map[string]any)["reviewed"] != true {
		t.Errorf("chart does not show the review: %v", c["recent_lab_results"])
	}

	// An outside lab's document: the nurse uploads through the files module, the doctor reads it, nobody else.
	code, ext := do("POST", "/api/v1/lab-orders", doc, fmt.Sprintf(`{"patient_id":"%s","tests":["DENGUE_NS1"],"priority":"routine","destination":"external","external_lab_name":"Prodia"}`, patID))
	if code != 201 {
		t.Fatalf("outside order: %d %v", code, ext)
	}
	ns1 := "/api/v1/lab-results/" + ext["items"].([]any)[0].(map[string]any)["result_id"].(string) + "/result"
	pdf := append([]byte("%PDF-1.4\n"), make([]byte, 64)...)
	upload := func(userID, purpose string) string {
		who := authctx.Principal{UserID: userID}
		sum := sha256.Sum256(pdf)
		d, err := filesSvc.Declare(ctx, who, filesservice.DeclareInput{Purpose: purpose, FileName: "prodia-ns1.pdf", ContentType: "application/pdf", SizeBytes: int64(len(pdf)), SHA256: hex.EncodeToString(sum[:])})
		if err != nil {
			t.Fatalf("declare: %v", err)
		}
		objects.Put(d.File.StorageKey, "application/pdf", pdf)
		f, err := filesSvc.Complete(ctx, who, d.File.ID)
		if err != nil {
			t.Fatalf("complete: %v", err)
		}
		return f.ID
	}
	if code, e := do("PUT", ns1, nurse, `{"assessment":"abnormal"}`); code != 422 || e["error"].(map[string]any)["code"] != "file_required" {
		t.Errorf("no document: %d %v", code, e)
	}
	if code, _ := do("PUT", ns1, nurse, fmt.Sprintf(`{"result_file_id":%q}`, upload(nurseID, "sketch"))); code != 422 {
		t.Errorf("a file of another purpose: %d", code)
	}
	file := upload(nurseID, "lab_result")
	code, r = do("PUT", ns1, front, fmt.Sprintf(`{"result_file_id":%q,"assessment":"abnormal","comment":"Positive for NS1 antigen, as written on the report"}`, file)) // the front desk may not: the file is the nurse's
	if code != 422 {
		t.Errorf("front desk used the nurse's file: %d %v", code, r)
	}
	code, r = do("PUT", ns1, nurse, fmt.Sprintf(`{"result_file_id":%q,"assessment":"abnormal","comment":"Positive for NS1 antigen, as written on the report"}`, file))
	rf, _ := r["result_file"].(map[string]any)
	if code != 200 || r["flag"] != "abnormal" || rf == nil || rf["name"] != "prodia-ns1.pdf" || rf["download_url"] == "" || rf["file_id"] != file || r["collected_at"] != nil {
		t.Fatalf("upload: %d %v", code, r)
	}
	if code, r := do("GET", "/api/v1/lab-results/"+r["id"].(string), doc, ""); code != 200 || r["result_file"] == nil {
		t.Errorf("the doctor reads the result: %d %v", code, r)
	}
	if _, err := filesSvc.Get(ctx, principals[doc], file, "inline"); err != nil {
		t.Errorf("the facility's doctor cannot download the document: %v", err)
	}
	for name, token := range map[string]string{"front desk": front, "another facility's doctor": docB} {
		if _, err := filesSvc.Get(ctx, principals[token], file, "inline"); !errors.Is(err, filesdomain.ErrNotFound) {
			t.Errorf("%s downloads the document: %v", name, err)
		}
	}

	// Two nurses enter the last two held results at once: the visit returns exactly once.
	start2 := start.Add(2 * time.Hour)
	res2, err := stack.appointments.Book(ctx, bookInput(facA, docID, start2))
	if err != nil {
		t.Fatalf("book 2: %v", err)
	}
	visit2 := res2.Appointment.ID
	if code, body := do("POST", "/api/v1/visits/"+visit2+"/check-in", front, fmt.Sprintf(`{"patient_id":"%s"}`, patID)); code != 200 {
		t.Fatalf("check-in 2: %d %v", code, body)
	}
	if code, body := do("POST", "/api/v1/visits/"+visit2+"/call", doc, ``); code != 200 {
		t.Fatalf("call 2: %d %v", code, body)
	}
	code, o2 := do("POST", "/api/v1/lab-orders", doc, fmt.Sprintf(`{"patient_id":"%s","visit_id":"%s","tests":["CBC","CRP"],"priority":"urgent","destination":"internal","wait_for_visit":true}`, patID, visit2))
	if code != 201 || o2["wait_for_visit"] != true {
		t.Fatalf("order 2: %d %v", code, o2)
	}
	var wg sync.WaitGroup
	codes := make([]int, 2)
	bodies := []string{
		`{"values":[{"analyte_code":"HGB","value":12},{"analyte_code":"WBC","value":7},{"analyte_code":"PLT","value":300},{"analyte_code":"HCT","value":38}]}`,
		`{"values":[{"analyte_code":"CRP","value":2}]}`,
	}
	for i, item := range o2["items"].([]any) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i], _ = do("PUT", "/api/v1/lab-results/"+item.(map[string]any)["result_id"].(string)+"/result", []string{nurse, nurse2}[i], bodies[i])
		}()
	}
	wg.Wait()
	if codes[0] != 200 || codes[1] != 200 {
		t.Fatalf("parallel entries: %v", codes)
	}
	if a2, err := stack.appointments.Visit(ctx, facA, visit2); err != nil || a2.Status != "back_from_lab" {
		t.Fatalf("visit 2 after two parallel entries: %v %v", a2.Status, err)
	}
	var moves int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE action = 'visit.back_from_lab' AND resource_id = $1`, visit2).Scan(&moves); err != nil || moves != 1 {
		t.Errorf("visit moved %d times: %v", moves, err)
	}

	// Facility B sees none of it.
	if code, l := do("GET", "/api/v1/lab-results", nurseB, ""); code != 200 || len(l["data"].([]any)) != 0 || l["counts"].(map[string]any)["all"] != float64(0) {
		t.Errorf("B lists: %d %v", code, l)
	}
	if code, _ := do("GET", cbc, docB, ""); code != 404 {
		t.Errorf("B reads A's result: %d", code)
	}

	// Audit: every read and write has a row, and none holds values, comments or interpretations.
	for _, action := range []string{"lab.result.list", "lab.result.read", "lab.result.enter", "lab.result.review", "lab.value.read"} {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE facility_id = $1 AND action = $2`, facA, action).Scan(&n); err != nil || n == 0 {
			t.Errorf("no audit rows for %s: %d %v", action, n, err)
		}
	}
	var leaked int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE action LIKE 'lab.%' AND (metadata::text ILIKE '%anemia%' OR metadata::text ILIKE '%10.1%' OR metadata::text ILIKE '%NS1 antigen%' OR metadata::text ILIKE '%iron%')`).Scan(&leaked); err != nil || leaked != 0 {
		t.Fatalf("result content in audit metadata: %d %v", leaked, err)
	}
}
