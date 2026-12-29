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

	authservice "github.com/sangmul/medikmu-backend/internal/auth/service"
	authstore "github.com/sangmul/medikmu-backend/internal/auth/store"
	facilitiesdomain "github.com/sangmul/medikmu-backend/internal/facilities/domain"
	facilitiesservice "github.com/sangmul/medikmu-backend/internal/facilities/service"
	facilitiesstore "github.com/sangmul/medikmu-backend/internal/facilities/store"
	notificationsservice "github.com/sangmul/medikmu-backend/internal/notifications/service"
	notificationsstore "github.com/sangmul/medikmu-backend/internal/notifications/store"
	patientshttp "github.com/sangmul/medikmu-backend/internal/patients/http"
	pharmacyhttp "github.com/sangmul/medikmu-backend/internal/pharmacy/http"
	pharmacyservice "github.com/sangmul/medikmu-backend/internal/pharmacy/service"
	pharmacystore "github.com/sangmul/medikmu-backend/internal/pharmacy/store"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/idempotency"
	rxhttp "github.com/sangmul/medikmu-backend/internal/prescriptions/http"
)

// TestPharmacyDispenseEndToEnd runs the pickup desk against the real prescriptions, pharmacy and facilities modules: the sale, the
// stock and the prescription status commit or roll back together.
func TestPharmacyDispenseEndToEnd(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	au := audit.NewPostgres(pool)

	authSvc, err := authservice.New(authstore.New(pool), authservice.Config{JWTSecret: []byte("test-secret-test-secret-test-secret-123"), AccessTTL: time.Hour, RefreshTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	pair, err := authSvc.Register(ctx, authservice.RegisterInput{Email: "anindya@d.test", Password: "correct-horse", FullName: "dr. Anindya"})
	if err != nil {
		t.Fatal(err)
	}
	docAuth, _ := authSvc.VerifyAccessToken(pair.AccessToken)
	docID := docAuth.UserID
	principals := map[string]authctx.Principal{}
	verify := func(token string) (authctx.Principal, error) {
		if p, ok := principals[token]; ok {
			return p, nil
		}
		return authctx.Principal{}, fmt.Errorf("unknown token")
	}
	facSvc := facilitiesservice.New(facilitiesstore.New(pool), au)
	notifSvc := notificationsservice.New(notificationsstore.New(pool))
	stack := newClinicalStack(pool, au, nil)
	stack.rxSigner.auth = authSvc
	stack.rxSettings.facilities = facSvc
	stack.rxNotices.svc = notifSvc
	ph := pharmacyservice.New(pharmacystore.New(pool), au, pharmacyservice.WithDesk(&pharmacyDesk{rx: stack.rx}), pharmacyservice.WithIdentity(pharmacyIdentity{facSvc}))
	stack.rxPlanner.svc = ph
	idem := idempotency.NewMemory()
	srv := httpx.NewRouter(config.Config{},
		patientshttp.New(stack.patients, verify).Mount,
		rxhttp.New(stack.rx, verify, rxhttp.WithIdempotency(idem)).Mount,
		pharmacyhttp.New(ph, verify, pharmacyhttp.WithIdempotency(idem)).Mount)

	insertFacility := func(name, kind string) string {
		var id string
		if err := pool.QueryRow(ctx, `INSERT INTO facilities (name, kind, address, phone, created_by, sia_number) VALUES ($1, $2, 'Jl. Kemang Raya No. 18', '+622171912399', $3::uuid, 'SIA-0123/2026') RETURNING id::text`, name, kind, docID).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	facA := insertFacility("Klinik Sehat Bersama", "clinic")
	pharmacy := insertFacility("Apotek Klinik Sehat Bersama", "pharmacy")
	member := func(user, facility, role string) {
		if _, err := pool.Exec(ctx, `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, $3)`, user, facility, role); err != nil {
			t.Fatal(err)
		}
	}
	member(docID, facA, "doctor")
	member(docID, pharmacy, "admin")
	principals["token-doc"] = authctx.Principal{UserID: docID, FacilityID: facA, Role: "doctor"}
	if err := authSvc.SetSigningPin(ctx, principals["token-doc"], "482916", "correct-horse"); err != nil {
		t.Fatal(err)
	}
	login := func(email, facility, role, name string) (string, string) {
		var id string
		if err := pool.QueryRow(ctx, `INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', $2) RETURNING id::text`, email, name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		member(id, facility, role)
		principals["token-"+email] = authctx.Principal{UserID: id, FacilityID: facility, Role: role}
		return "token-" + email, id
	}
	front, _ := login("rina@d.test", facA, "staff", "Rina")
	apt, _ := login("wulan@dp.test", pharmacy, "pharmacist", "apt. Wulan")
	aptStaff, _ := login("sari@dp.test", pharmacy, "staff", "Sari")
	doc := "token-doc"
	pharmAdmin := authctx.Principal{UserID: docID, FacilityID: pharmacy, Role: "admin"}
	if _, err := facSvc.UpdateSettings(ctx, pharmAdmin, facilitiesdomain.Settings{PharmacyBilling: "separate", AcceptsPrescriptions: true, PharmacistRequired: true,
		AcceptedPayments: facilitiesdomain.PaymentMethods{Cash: true}}); err != nil {
		t.Fatalf("opt in: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO pharmacy_settings (facility_id, pharmacy_billing, pharmacist_required) VALUES ($1, 'separate', true) ON CONFLICT (facility_id) DO UPDATE SET pharmacist_required = true`, pharmacy); err != nil {
		t.Fatalf("pharmacy settings: %v", err)
	}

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
	count := func(q string, args ...any) int {
		var n int
		if err := pool.QueryRow(ctx, q, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return n
	}

	// Catalogue and stock: paracetamol syrup 28000, 3 bottles; an expired-soon batch is not needed here.
	aptP := principals[apt]
	prod, err := ph.CreateProduct(ctx, aptP, pharmacyservice.ProductInput{Name: "Paracetamol syrup", Strength: "120 mg / 5 mL", Group: "Analgesic", Unit: "bottle", Price: 28000, MinStock: 1, MedicineID: "PARACETAMOL_SYR_120"})
	if err != nil {
		t.Fatal(err)
	}
	cost := int64(17000)
	if _, err := ph.ReceiveStock(ctx, aptP, pharmacyservice.ReceiveInput{ProductID: prod.ID, BatchNo: "AS-2403", Expiry: "2028-11-20", Qty: 3, UnitCost: &cost}); err != nil {
		t.Fatal(err)
	}
	stockOf := func() int {
		return count(`SELECT COALESCE(sum(qty), 0)::int FROM batches WHERE facility_id = $1 AND product_id = $2`, pharmacy, prod.ID)
	}

	code, pbody := do("POST", "/api/v1/patients", front, `{"full_name":"Salsabila Nur","sex":"F","birth_date":"2024-07-14","phone":"0812-3456-7890","payment_type":"private","consent":true,"guardian_name":"Ibu Retno","guardian_relation":"mother"}`)
	if code != 201 {
		t.Fatalf("patient: %d %v", code, pbody)
	}
	sendRx := func() string {
		body := fmt.Sprintf(`{"patient_id":"%s","weight_kg":11.8,"weight_source":"manual","items":[
		  {"medicine_code":"PARACETAMOL_SYR_120","name":"Paracetamol syrup","strength":"120 mg / 5 mL","dose":"5 mL","frequency":"3 times a day, after meals","doses_per_day":3,"duration":"3 days","quantity":"1 bottle (60 mL)"}]}`, pbody["id"].(string))
		code, rx := do("POST", "/api/v1/prescriptions", doc, body)
		if code != 201 {
			t.Fatalf("create: %d %v", code, rx)
		}
		id := rx["id"].(string)
		if code, m := do("POST", "/api/v1/prescriptions/"+id+"/sign", doc, fmt.Sprintf(`{"destination":{"kind":"pharmacy","pharmacy_id":"%s"},"signing_pin":"482916"}`, pharmacy)); code != 200 {
			t.Fatalf("send: %d %v", code, m)
		}
		return id
	}
	rxID := sendRx()
	base := "/api/v1/pharmacy/prescriptions/" + rxID
	dispense := `{"collector":{"relation":"other","name":"Pak Budi, the uncle, with a signed note","id_checked":true},"payment":{"method":"cash","paid":100000},"fees":[{"label":"Racikan batuk","amount":15000}]}`

	// Not ready yet: nothing to hand over. Then verify and ready.
	if code, m := do("POST", base+"/dispense", apt, dispense, "Idempotency-Key", "k0"); code != 409 || errCode(m) != "invalid_status_transition" {
		t.Fatalf("not ready: %d %v", code, m)
	}
	for _, step := range []string{"verify", "ready"} {
		if code, m := do("POST", base+"/"+step, apt, ""); code != 200 {
			t.Fatalf("%s: %d %v", step, code, m)
		}
	}

	// The preview changes nothing.
	code, pv := do("GET", base+"/dispense-preview", apt, "")
	if code != 200 || pv["catalogue_value"] != float64(28000) || len(pv["lines"].([]any)) != 1 || len(pv["allocations"].([]any)) != 1 || pv["default_mode"] != "here" || pv["needs_witness"] != false {
		t.Fatalf("preview: %d %v", code, pv)
	}
	if stockOf() != 3 {
		t.Fatalf("preview deducted stock: %d", stockOf())
	}

	// Guards: staff cannot while the pharmacist is required; the collector must be checked and named; cash must cover the total.
	if code, m := do("POST", base+"/dispense", aptStaff, dispense, "Idempotency-Key", "k1"); code != 403 || errCode(m) != "pharmacist_required" {
		t.Fatalf("staff: %d %v", code, m)
	}
	if code, m := do("POST", base+"/dispense", apt, strings.Replace(dispense, `"id_checked":true`, `"id_checked":false`, 1), "Idempotency-Key", "k2"); code != 422 || errCode(m) != "collector_id_unchecked" {
		t.Fatalf("id unchecked: %d %v", code, m)
	}
	if code, m := do("POST", base+"/dispense", apt, strings.Replace(dispense, `Pak Budi, the uncle, with a signed note`, `ab`, 1), "Idempotency-Key", "k3"); code != 422 || errCode(m) != "collector_note_required" {
		t.Fatalf("collector note: %d %v", code, m)
	}
	if code, m := do("POST", base+"/dispense", apt, strings.Replace(dispense, `"paid":100000`, `"paid":40000`, 1), "Idempotency-Key", "k4"); code != 422 || errCode(m) != "cash_less_than_total" {
		t.Fatalf("cash short: %d %v", code, m)
	}
	// The failed attempt after the stock step rolled back all of it: stock, movements, sale, status.
	if stockOf() != 3 || count(`SELECT count(*) FROM stock_movements WHERE facility_id = $1 AND type = 'dispense'`, pharmacy) != 0 || count(`SELECT count(*) FROM sales WHERE facility_id = $1`, pharmacy) != 0 {
		t.Fatalf("a failed hand-over left changes: stock %d", stockOf())
	}
	if _, m := do("GET", base, apt, ""); m["status"] != "ready_for_pickup" {
		t.Fatalf("status after failure: %v", m["status"])
	}
	if code, m := do("POST", base+"/dispense", apt, strings.Replace(dispense, `"method":"cash"`, `"billed":true,"method":"cash"`, 1), "Idempotency-Key", "k5"); code != 409 || errCode(m) != "visit_not_found" {
		t.Fatalf("billing a visit of another facility: %d %v", code, m)
	}

	// The hand-over: 28000 + 15000 = 43000, change 57000, one bottle FEFO, cost 17000.
	code, res := do("POST", base+"/dispense", apt, dispense, "Idempotency-Key", "k6")
	if code != 201 {
		t.Fatalf("dispense: %d %v", code, res)
	}
	sale, _ := res["sale"].(map[string]any)
	if sale["number"] != "INV-"+time.Now().In(time.FixedZone("WIB", 7*3600)).Format("06")+"-00001" || sale["value"] != float64(43000) || sale["total"] != float64(43000) || sale["paid"] != float64(100000) ||
		sale["change"] != float64(57000) || sale["method"] != "cash" || sale["cost"] != float64(17000) || sale["cost_known"] != true || sale["customer"] != "Salsabila Nur" ||
		len(sale["allocations"].([]any)) != 1 || res["prescription"].(map[string]any)["status"] != "collected" {
		t.Fatalf("sale: %v", res)
	}
	if stockOf() != 2 || count(`SELECT count(*) FROM stock_movements WHERE facility_id = $1 AND type = 'dispense' AND qty = -1 AND ref LIKE 'RX-%'`, pharmacy) != 1 {
		t.Fatalf("stock %d", stockOf())
	}
	// A retry with the same key returns the same sale and deducts nothing; a new key finds the prescription collected.
	if code, again := do("POST", base+"/dispense", apt, dispense, "Idempotency-Key", "k6"); code != 201 || again["sale"].(map[string]any)["id"] != sale["id"] || stockOf() != 2 {
		t.Fatalf("replay: %d %v stock %d", code, again, stockOf())
	}
	if code, m := do("POST", base+"/dispense", apt, dispense, "Idempotency-Key", "k7"); code != 409 || errCode(m) != "invalid_status_transition" {
		t.Fatalf("second hand-over: %d %v", code, m)
	}

	// The receipt, and who may read it.
	code, rc := do("GET", "/api/v1/pharmacy/sales/"+sale["id"].(string)+"/receipt", apt, "")
	ph1, _ := rc["pharmacy"].(map[string]any)
	if code != 200 || rc["total"] != float64(43000) || ph1["name"] != "Apotek Klinik Sehat Bersama" || ph1["license_no"] != "SIA-0123/2026" || rc["footer_note"] != nil || rc["refunded"] != float64(0) || len(rc["returns"].([]any)) != 0 { // a standalone pharmacy has no clinic cashier to point to
		t.Fatalf("receipt: %d %v", code, rc)
	}
	if code, _ := do("GET", "/api/v1/pharmacy/sales/"+sale["id"].(string)+"/receipt", front, ""); code != 403 && code != 404 {
		t.Errorf("another facility's staff reads the receipt: %d", code)
	}
	if n := count(`SELECT count(*) FROM audit_logs WHERE facility_id = $1 AND action = 'pharmacy.dispense' AND patient_id IS NOT NULL AND metadata ? 'sale_id' AND NOT (metadata::text ILIKE '%Salsabila%')`, pharmacy); n != 1 {
		t.Errorf("dispense audit rows: %d", n)
	}

	// Two pharmacists hand over the last bottles at once: exactly the stock is sold, the rest is told insufficient_stock.
	ids := []string{sendRx(), sendRx(), sendRx()}
	for _, id := range ids {
		for _, step := range []string{"verify", "ready"} {
			if code, m := do("POST", "/api/v1/pharmacy/prescriptions/"+id+"/"+step, apt, ""); code != 200 {
				t.Fatalf("%s: %d %v", step, code, m)
			}
		}
	}
	// Two bottles are left for three prescriptions.
	var wg sync.WaitGroup
	codes := make([]int, len(ids))
	for i, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i], _ = do("POST", "/api/v1/pharmacy/prescriptions/"+id+"/dispense", apt, `{"collector":{"relation":"patient_or_guardian","id_checked":true},"payment":{"method":"qris"}}`, "Idempotency-Key", fmt.Sprintf("c%d", i))
		}()
	}
	wg.Wait()
	ok, short := 0, 0
	for _, c := range codes {
		switch c {
		case 201:
			ok++
		case 409:
			short++
		}
	}
	if ok != 2 || short != 1 || stockOf() != 0 {
		t.Fatalf("concurrent hand-over: codes %v stock %d", codes, stockOf())
	}

	// #62: a counter sale and a return are idempotent too, and staff may sell but not refund.
	if _, err := ph.ReceiveStock(ctx, aptP, pharmacyservice.ReceiveInput{ProductID: prod.ID, BatchNo: "AS-2404", Expiry: "2028-12-20", Qty: 5, UnitCost: &cost}); err != nil {
		t.Fatal(err)
	}
	counter := fmt.Sprintf(`{"cart":[{"product_id":"%s","qty":2}],"method":"cash","paid":100000,"customer":"Ibu Sari"}`, prod.ID)
	code, cs := do("POST", "/api/v1/pharmacy/sales", aptStaff, counter, "Idempotency-Key", "s1")
	if code != 201 || cs["source"] != "counter" || cs["total"] != float64(56000) || cs["change"] != float64(44000) || cs["state"] != "complete" || stockOf() != 3 {
		t.Fatalf("counter sale: %d %v stock %d", code, cs, stockOf())
	}
	if code, again := do("POST", "/api/v1/pharmacy/sales", aptStaff, counter, "Idempotency-Key", "s1"); code != 201 || again["id"] != cs["id"] || stockOf() != 3 {
		t.Fatalf("counter replay: %d %v stock %d", code, again, stockOf())
	}
	retBody := fmt.Sprintf(`{"items":[{"product_id":"%s","qty":1}],"reason":"wrong_medicine","restock":true}`, prod.ID)
	retURL := "/api/v1/pharmacy/sales/" + cs["id"].(string) + "/returns"
	if code, m := do("POST", retURL, aptStaff, retBody, "Idempotency-Key", "r0"); code != 403 {
		t.Fatalf("staff refunds: %d %v", code, m)
	}
	code, rt := do("POST", retURL, apt, retBody, "Idempotency-Key", "r1")
	if code != 201 || rt["sale"].(map[string]any)["state"] != "partly_returned" || rt["return"].(map[string]any)["amount"] != float64(28000) || stockOf() != 4 {
		t.Fatalf("return: %d %v stock %d", code, rt, stockOf())
	}
	if code, again := do("POST", retURL, apt, retBody, "Idempotency-Key", "r1"); code != 201 || again["return"].(map[string]any)["id"] != rt["return"].(map[string]any)["id"] || stockOf() != 4 {
		t.Fatalf("return replay: %d %v stock %d", code, again, stockOf())
	}
	if code, lst := do("GET", "/api/v1/pharmacy/sales?source=counter", apt, ""); code != 200 || lst["totals"].(map[string]any)["count"] != float64(1) || lst["totals"].(map[string]any)["refunds"] != float64(28000) {
		t.Fatalf("list: %d %v", code, lst)
	}

	// reports: the HTTP shapes, the roles and the audited export
	today := time.Now().In(time.FixedZone("WIB", 7*3600)).Format("2006-01-02")
	if code, rep := do("GET", "/api/v1/pharmacy/reports/summary?period=today", apt, ""); code != 200 || rep["count"].(float64) < 1 || rep["by_day"] == nil || rep["top"] == nil {
		t.Fatalf("summary: %d %v", code, rep)
	}
	if code, m := do("GET", "/api/v1/pharmacy/reports/summary?from=2020-01-01&to=2026-12-31", apt, ""); code != 422 || errCode(m) != "range_too_large" {
		t.Fatalf("range: %d %v", code, m)
	}
	if code, _ := do("GET", "/api/v1/pharmacy/reports/summary", aptStaff, ""); code != 403 {
		t.Fatalf("staff summary: %d", code)
	}
	if code, ev := do("GET", "/api/v1/pharmacy/reports/expiry-risk?within_days=3650", apt, ""); code != 200 || ev["totals"] == nil {
		t.Fatalf("expiry: %d %v", code, ev)
	}
	if code, v := do("GET", "/api/v1/pharmacy/reports/stock-valuation", apt, ""); code != 200 || v["at_cost"] == nil || v["by_group"] == nil {
		t.Fatalf("valuation: %d %v", code, v)
	}
	csvReq := httptest.NewRequest("GET", "/api/v1/pharmacy/reports/sales.csv?from="+today+"&to="+today, nil)
	csvReq.Header.Set("Authorization", "Bearer "+apt)
	csvRec := httptest.NewRecorder()
	srv.ServeHTTP(csvRec, csvReq)
	if csvRec.Code != 200 || !strings.HasPrefix(csvRec.Header().Get("Content-Type"), "text/csv") || !strings.HasPrefix(csvRec.Body.String(), "Number,Date and time,Source,Prescription,Customer,Payment,Medicine") {
		t.Fatalf("csv: %d %s %q", csvRec.Code, csvRec.Header().Get("Content-Type"), csvRec.Body.String())
	}
	if n := count(`SELECT count(*) FROM audit_logs WHERE action = 'pharmacy.export.sales'`); n != 1 {
		t.Errorf("export audit rows: %d", n)
	}
}
