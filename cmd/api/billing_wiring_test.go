package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"sync"
	"testing"

	billinghttp "github.com/sangmul/medikmu-backend/internal/billing/http"
	billingservice "github.com/sangmul/medikmu-backend/internal/billing/service"
	billingstore "github.com/sangmul/medikmu-backend/internal/billing/store"
	doctorsservice "github.com/sangmul/medikmu-backend/internal/doctors/service"
	doctorsstore "github.com/sangmul/medikmu-backend/internal/doctors/store"
	facilitiesservice "github.com/sangmul/medikmu-backend/internal/facilities/service"
	facilitiesstore "github.com/sangmul/medikmu-backend/internal/facilities/store"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/idempotency"
)

func TestBillingEndToEnd(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	au := audit.NewPostgres(pool)
	stack := newClinicalStack(pool, au, nil)
	doctorsSvc := doctorsservice.New(doctorsstore.New(pool), au)
	facSvc := facilitiesservice.New(facilitiesstore.New(pool), au)
	svc := billingservice.New(billingstore.New(pool), billingVisits{stack.appointments}, billingPatients{stack.patients}, billingFees{doctorsSvc}, au,
		billingservice.WithDiagnoses(billingDiagnoses{stack.records}), billingservice.WithFacility(billingFacility{facSvc}))
	principals := map[string]authctx.Principal{}
	verify := func(token string) (authctx.Principal, error) {
		if p, ok := principals[token]; ok {
			return p, nil
		}
		return authctx.Principal{}, fmt.Errorf("unknown token")
	}
	srv := httpx.NewRouter(config.Config{}, billinghttp.New(svc, verify, billinghttp.WithIdempotency(idempotency.NewPostgres(pool))).Mount)

	one := func(q string, args ...any) string {
		var s string
		if err := pool.QueryRow(ctx, q, args...).Scan(&s); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return s
	}
	exec := func(q string, args ...any) {
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	fac := one(`INSERT INTO facilities (name, kind, address, city, timezone, phone) VALUES ('Klinik Sehat', 'clinic', 'Jl. A 1', 'Jakarta', 'Asia/Jakarta', '+62217000001') RETURNING id::text`)
	fac2 := one(`INSERT INTO facilities (name, kind, address, city, timezone, phone) VALUES ('Klinik Lain', 'clinic', 'Jl. B', 'Jakarta', 'Asia/Jakarta', '+62217000002') RETURNING id::text`)
	n := 0
	person := func(token, f, role string) string {
		n++
		id := one(`INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', $2) RETURNING id::text`, fmt.Sprintf("u%d@x.test", n), "Pegawai "+token)
		exec(`INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, $3)`, id, f, role)
		principals[token] = authctx.Principal{UserID: id, FacilityID: f, Role: role}
		return id
	}
	person("admin", fac, "admin")
	staffID := person("staff", fac, "staff")
	doc := person("doc", fac, "doctor")
	doc2 := person("doc2", fac, "doctor")
	person("finance", fac, "finance")
	person("nurse", fac, "nurse")
	person("other", fac2, "staff")
	exec(`UPDATE users SET full_name = 'dr. Anindya' WHERE id = $1`, doc)
	exec(`INSERT INTO doctor_profiles (facility_id, user_id, specialty, fee_in_person_idr, fee_video_idr, bookable) VALUES ($1, $2, 'pediatrics', 150000, 100000, true)`, fac, doc)
	exec(`INSERT INTO doctor_profiles (facility_id, user_id, specialty, fee_in_person_idr, bookable) VALUES ($1, $2, 'general_practice', 0, true)`, fac, doc2)
	pat := one(`INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, consent_at)
		VALUES ($1, 'RM-1', 'Rendra Wijaya', 'M', '2020-06-01', '081200000001', 'private', now()) RETURNING id::text`, fac)
	bpjsPat := one(`INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, consent_at)
		VALUES ($1, 'RM-2', 'Dewi Anggraini', 'F', '1990-01-02', '081200000002', 'bpjs', now()) RETURNING id::text`, fac)
	slot := 0
	visit := func(patient, doctor, status string) string {
		slot++
		return one(`INSERT INTO appointments (facility_id, doctor_user_id, patient_id, starts_at, minutes, status, kind, source)
			VALUES ($1, $2, $3, (date_trunc('day', now() AT TIME ZONE 'Asia/Jakarta') AT TIME ZONE 'Asia/Jakarta') + ($5 || ' minutes')::interval, 15, $4, 'inperson', 'staff') RETURNING id::text`, fac, doctor, patient, status, fmt.Sprint(slot*20))
	}
	v1, vBooked, vBPJS, vNoFee := visit(pat, doc, "waiting"), visit(pat, doc, "booked"), visit(bpjsPat, doc, "done"), visit(pat, doc2, "waiting")

	do := func(method, path, token, key string, body any) (int, map[string]any) {
		var rd *bytes.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			rd = bytes.NewReader(raw)
		} else {
			rd = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, rd)
		req.Header.Set("Authorization", "Bearer "+token)
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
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
	totals := func(m map[string]any) (float64, float64, float64) {
		t := m["totals"].(map[string]any)
		return t["total"].(float64), t["covered"].(float64), t["payable"].(float64)
	}

	// Open: roles, visit rules, idempotent per visit.
	for _, tok := range []string{"doc", "finance", "nurse"} {
		if code, _ := do("POST", "/api/v1/bills", tok, "", map[string]any{"visit_id": v1}); code != 403 {
			t.Errorf("%s opens a bill: %d", tok, code)
		}
	}
	if code, m := do("POST", "/api/v1/bills", "staff", "", map[string]any{"visit_id": vBooked}); code != 409 || errCode(m) != "visit_not_billable" {
		t.Errorf("a booked visit: %d %v", code, m)
	}
	if code, m := do("POST", "/api/v1/bills", "staff", "", map[string]any{"visit_id": "00000000-0000-0000-0000-000000000001"}); code != 404 || errCode(m) != "visit_not_found" {
		t.Errorf("unknown visit: %d %v", code, m)
	}
	if code, m := do("POST", "/api/v1/bills", "other", "", map[string]any{"visit_id": v1}); code != 404 {
		t.Errorf("another facility's visit: %d %v", code, m)
	}
	code, bill := do("POST", "/api/v1/bills", "staff", "", map[string]any{"visit_id": v1})
	if code != 201 || bill["status"] != "open" || bill["patient_name"] != "Rendra Wijaya" || bill["doctor_name"] != "dr. Anindya" || bill["patient_age_label"] == "" {
		t.Fatalf("open: %d %v", code, bill)
	}
	if t0, c0, p0 := totals(bill); t0 != 150000 || c0 != 0 || p0 != 150000 {
		t.Errorf("consultation fee on the bill: %v", bill["totals"])
	}
	id := bill["id"].(string)
	if num, _ := bill["number"].(string); len(num) != 12 || num[:4] != "BIL-" {
		t.Errorf("number: %v", bill["number"])
	}
	if d := bill["diagnosis"].(map[string]any); d["claim_problem"] != "The doctor has not entered a diagnosis for this visit." {
		t.Errorf("claim problem: %v", d)
	}
	if code, again := do("POST", "/api/v1/bills", "admin", "", map[string]any{"visit_id": v1}); code != 200 || again["id"] != id {
		t.Errorf("open twice: %d %v", code, again)
	}
	if code, nf := do("POST", "/api/v1/bills", "staff", "", map[string]any{"visit_id": vNoFee}); code != 201 || len(nf["lines"].([]any)) != 0 {
		t.Errorf("no fee, no consultation line: %d %v", code, nf)
	}

	// Lines.
	add := func(token string, body map[string]any) (int, map[string]any) {
		return do("POST", "/api/v1/bills/"+id+"/lines", token, "", body)
	}
	if code, m := add("doc", map[string]any{"kind": "other", "label": "Injeksi", "amount": 45000}); code != 403 {
		t.Errorf("doctor adds a line: %d %v", code, m)
	}
	for name, body := range map[string]map[string]any{
		"lab kind":   {"kind": "lab", "label": "Darah lengkap", "amount": 75000},
		"short":      {"kind": "other", "label": "x", "amount": 1000},
		"zero":       {"kind": "other", "label": "Injeksi", "amount": 0},
		"negative":   {"kind": "other", "label": "Injeksi", "amount": -5},
		"too big":    {"kind": "other", "label": "Injeksi", "amount": 100000001},
		"fractional": {"kind": "other", "label": "Injeksi", "amount": 10.5},
		"covered":    {"kind": "other", "label": "Injeksi", "amount": 1000, "covered": true},
	} {
		if code, m := add("staff", body); code != 422 {
			t.Errorf("%s: %d %v", name, code, m)
		} else if name == "lab kind" && errCode(m) != "kind_not_allowed" {
			t.Errorf("lab kind code: %v", m)
		}
	}
	code, b2 := add("staff", map[string]any{"kind": "other", "label": "Injeksi", "amount": 45000})
	if code != 201 {
		t.Fatalf("add line: %d %v", code, b2)
	}
	if t2, _, p2 := totals(b2); t2 != 195000 || p2 != 195000 {
		t.Errorf("totals after the line: %v", b2["totals"])
	}
	var injectionLine, consultLine string
	for _, l := range b2["lines"].([]any) {
		lm := l.(map[string]any)
		if lm["kind"] == "other" {
			injectionLine = lm["id"].(string)
		} else {
			consultLine = lm["id"].(string)
		}
	}
	// Lab and medicine lines come from their modules, through the service.
	if err := svc.AddLines(ctx, fac, v1, []billingservice.ModuleLine{{Kind: "lab", Label: "Darah lengkap", Amount: 75000, Module: "labs", SourceID: "o1"}}); err != nil {
		t.Fatal(err)
	}
	if err := svc.AddLines(ctx, fac, v1, []billingservice.ModuleLine{{Kind: "lab", Label: "Darah lengkap", Amount: 75000, Module: "labs", SourceID: "o1"}}); err != nil {
		t.Fatal(err)
	}
	if err := svc.AddLines(ctx, fac, v1, []billingservice.ModuleLine{{Kind: "lab", Label: "Tes", Amount: 1000, Module: "labs", SourceID: "o2", Covered: true}}); err == nil {
		t.Error("a covered line on a private patient bill")
	}
	_, got := do("GET", "/api/v1/bills/"+id, "staff", "", nil)
	var labLine string
	for _, l := range got["lines"].([]any) {
		if l.(map[string]any)["kind"] == "lab" {
			labLine = l.(map[string]any)["id"].(string)
		}
	}
	if t3, _, _ := totals(got); t3 != 270000 || len(got["lines"].([]any)) != 3 {
		t.Errorf("a module line is added once: %v", got["totals"])
	}
	if code, m := do("DELETE", "/api/v1/bills/"+id+"/lines/"+labLine, "staff", "", nil); code != 409 || errCode(m) != "line_not_removable" {
		t.Errorf("remove a lab line: %d %v", code, m)
	}
	if code, m := do("DELETE", "/api/v1/bills/"+id+"/lines/00000000-0000-0000-0000-000000000001", "staff", "", nil); code != 404 || errCode(m) != "line_not_found" {
		t.Errorf("unknown line: %d %v", code, m)
	}
	if code, m := do("DELETE", "/api/v1/bills/"+id+"/lines/"+injectionLine, "staff", "", nil); code != 200 || len(m["lines"].([]any)) != 2 {
		t.Errorf("remove a cashier line: %d %v", code, m)
	}
	_ = consultLine

	// Isolation and reads.
	for _, p := range []struct{ m, path string }{{"GET", "/api/v1/bills/" + id}, {"POST", "/api/v1/bills/" + id + "/lines"}, {"GET", "/api/v1/bills/" + id + "/receipt"}} {
		if code, _ := do(p.m, p.path, "other", "", map[string]any{"kind": "other", "label": "xx", "amount": 1}); code != 404 {
			t.Errorf("another facility %s %s: %d", p.m, p.path, code)
		}
	}
	if code, _ := do("GET", "/api/v1/bills/"+id, "doc2", "", nil); code != 404 {
		t.Errorf("another doctor's bill: %d", code)
	}
	if code, _ := do("GET", "/api/v1/bills/"+id, "doc", "", nil); code != 200 {
		t.Errorf("the visit's doctor reads: %d", code)
	}
	if code, _ := do("GET", "/api/v1/bills/"+id, "nurse", "", nil); code != 403 {
		t.Errorf("nurse reads: %d", code)
	}
	if one(`SELECT count(*)::text FROM audit_logs WHERE action = 'bill.read' AND resource_id = $1`, id) == "0" {
		t.Error("bill.read is audited")
	}

	// Payment: key required, cash must cover, idempotent, atomic, immutable.
	pay := func(token, key string, body map[string]any) (int, map[string]any) {
		return do("POST", "/api/v1/bills/"+id+"/payments", token, key, body)
	}
	if code, m := pay("staff", "", map[string]any{"method": "cash", "received": 200000}); code != 400 || errCode(m) != "idempotency_key_missing" {
		t.Errorf("no key: %d %v", code, m)
	}
	if code, _ := pay("doc", "k0", map[string]any{"method": "qris"}); code != 403 {
		t.Errorf("doctor pays: %d", code)
	}
	if code, _ := pay("staff", "k0", map[string]any{"method": "bitcoin"}); code != 422 {
		t.Errorf("bad method: %d", code)
	}
	if code, m := pay("staff", "k1", map[string]any{"method": "cash", "received": 100000}); code != 422 || errCode(m) != "cash_insufficient" {
		t.Errorf("short cash: %d %v", code, m)
	} else if d := m["error"].(map[string]any)["details"].(map[string]any); d["due"] != float64(225000) || d["received"] != float64(100000) {
		t.Errorf("cash details: %v", d)
	}
	var wg sync.WaitGroup
	results := make([]int, 4)
	paid := make([]map[string]any, 4)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], paid[i] = pay("staff", "key-pay-1", map[string]any{"method": "cash", "received": 250000})
		}()
	}
	wg.Wait()
	created := 0
	for i, c := range results {
		if c == 201 {
			created++
		} else if c != 409 && c != 201 {
			t.Errorf("parallel payment %d: %d %v", i, c, paid[i])
		}
	}
	if created == 0 {
		t.Fatalf("no payment went through: %v", results)
	}
	if one(`SELECT count(*)::text FROM bill_payments WHERE bill_id = $1`, id) != "1" {
		t.Error("one payment, whatever the retries")
	}
	code, replay := pay("staff", "key-pay-1", map[string]any{"method": "cash", "received": 250000})
	if code != 201 || replay["status"] != "paid" {
		t.Errorf("replay: %d %v", code, replay)
	}
	p := replay["payment"].(map[string]any)
	if p["method"] != "cash" || p["due"] != float64(225000) || p["received"] != float64(250000) || p["change"] != float64(25000) || p["paid_by"].(map[string]any)["user_id"] != staffID {
		t.Errorf("payment: %v", p)
	}
	if code, m := pay("staff", "key-pay-2", map[string]any{"method": "qris"}); code != 409 || errCode(m) != "bill_already_paid" {
		t.Errorf("a second payment: %d %v", code, m)
	}
	if code, m := add("staff", map[string]any{"kind": "other", "label": "Injeksi", "amount": 1000}); code != 409 || errCode(m) != "bill_already_paid" {
		t.Errorf("line on a paid bill: %d %v", code, m)
	}
	if code, m := do("DELETE", "/api/v1/bills/"+id+"/lines/"+consultLine, "staff", "", nil); code != 409 || errCode(m) != "bill_already_paid" {
		t.Errorf("remove from a paid bill: %d %v", code, m)
	}
	if err := svc.AddLines(ctx, fac, v1, []billingservice.ModuleLine{{Kind: "medicine", Label: "Obat", Amount: 1000, Module: "pharmacy", SourceID: "s1"}}); err == nil {
		t.Error("a module line on a paid bill is refused")
	}
	for _, k := range []string{"audit"} {
		_ = k
	}
	for _, a := range []string{"bill.open", "bill.line.add", "bill.line.remove", "bill.payment.create"} {
		if one(`SELECT count(*)::text FROM audit_logs WHERE action = $1 AND facility_id = $2`, a, fac) == "0" {
			t.Errorf("audit %s", a)
		}
	}

	// Receipt.
	if code, m := do("GET", "/api/v1/bills/"+id+"/receipt", "finance", "", nil); code != 200 || m["payable"] != float64(225000) || m["served_by"] != "Pegawai staff" || m["facility"].(map[string]any)["name"] != "Klinik Sehat" || m["covered_total"] != float64(0) {
		t.Errorf("receipt: %d %v", code, m)
	} else if notes := m["notes"].([]any); len(notes) != 1 {
		t.Errorf("the pharmacy note: %v", notes)
	}
	if code, _ := do("GET", "/api/v1/bills/"+id+"/receipt", "doc", "", nil); code != 403 {
		t.Errorf("doctor receipt: %d", code)
	}
	if code, m := do("GET", "/api/v1/bills/"+id+"/receipt?format=pdf", "staff", "", nil); code != 501 {
		t.Errorf("pdf: %d %v", code, m)
	}

	// A fully covered bill closes as bpjs.
	code, bb := do("POST", "/api/v1/bills", "staff", "", map[string]any{"visit_id": vBPJS})
	if code != 201 {
		t.Fatalf("bpjs bill: %d %v", code, bb)
	}
	bid := bb["id"].(string)
	if _, c, p := totals(bb); c != 150000 || p != 0 {
		t.Errorf("bpjs consultation is covered: %v", bb["totals"])
	}
	if code, m := do("POST", "/api/v1/bills/"+bid+"/payments", "staff", "kb1", map[string]any{"method": "cash", "received": 999}); code != 201 {
		t.Fatalf("bpjs close: %d %v", code, m)
	} else if p := m["payment"].(map[string]any); p["method"] != "bpjs" || p["due"] != float64(0) || p["received"] != float64(0) || p["change"] != float64(0) {
		t.Errorf("bpjs payment: %v", p)
	}
	// A bill with no lines cannot be paid.
	_, nf := do("GET", "/api/v1/bills?visit_id="+vNoFee, "staff", "", nil)
	nfID := nf["data"].([]any)[0].(map[string]any)["id"].(string)
	if code, m := do("POST", "/api/v1/bills/"+nfID+"/payments", "staff", "kn1", map[string]any{"method": "qris"}); code != 422 || errCode(m) != "bill_has_no_lines" {
		t.Errorf("no lines: %d %v", code, m)
	}

	// List and summary.
	code, list := do("GET", "/api/v1/bills?limit=2", "finance", "", nil)
	rows := list["data"].([]any)
	if code != 200 || len(rows) != 2 || list["next_cursor"] == nil || rows[0].(map[string]any)["status"] != "open" {
		t.Fatalf("list: %d %v", code, list)
	}
	if _, pg2 := do("GET", "/api/v1/bills?limit=2&cursor="+list["next_cursor"].(string), "finance", "", nil); len(pg2["data"].([]any)) != 1 {
		t.Errorf("second page: %v", pg2)
	}
	if code, own := do("GET", "/api/v1/bills", "doc", "", nil); code != 200 || len(own["data"].([]any)) != 2 {
		t.Errorf("a doctor lists their own bills only: %d %v", code, own)
	}
	if code, m := do("GET", "/api/v1/bills?status=weird", "staff", "", nil); code != 422 {
		t.Errorf("bad status: %d %v", code, m)
	}
	if code, m := do("GET", "/api/v1/bills?q=Rendra", "staff", "", nil); code != 200 || len(m["data"].([]any)) != 2 {
		t.Errorf("search by name: %d %v", code, m)
	}
	code, sum := do("GET", "/api/v1/bills/summary", "finance", "", nil)
	if code != 200 || sum["paid_count"] != float64(2) || sum["collected"] != float64(225000) || sum["covered_by_bpjs"] != float64(150000) || sum["open_count"] != float64(1) || sum["visits_without_bill"] != float64(0) {
		t.Errorf("summary: %d %v", code, sum)
	}
	if code, _ := do("GET", "/api/v1/bills/summary", "doc", "", nil); code != 403 {
		t.Errorf("doctor summary: %d", code)
	}

	// Numbers stay unique when many bills open at once.
	var visits []string
	for i := 0; i < 8; i++ {
		visits = append(visits, visit(pat, doc, "waiting"))
	}
	nums := make([]string, len(visits))
	for i, v := range visits {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if code, m := do("POST", "/api/v1/bills", "staff", "", map[string]any{"visit_id": v}); code == 201 {
				nums[i], _ = m["number"].(string)
			} else {
				t.Errorf("parallel open: %d %v", code, m)
			}
		}()
	}
	wg.Wait()
	seen := map[string]bool{}
	for _, nm := range nums {
		if nm == "" || seen[nm] {
			t.Errorf("duplicate or empty number %q in %v", nm, nums)
		}
		seen[nm] = true
	}
}
