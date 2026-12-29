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

	"github.com/jackc/pgx/v5/pgxpool"

	billingservice "github.com/sangmul/medikmu-backend/internal/billing/service"
	billingstore "github.com/sangmul/medikmu-backend/internal/billing/store"
	doctorsservice "github.com/sangmul/medikmu-backend/internal/doctors/service"
	doctorsstore "github.com/sangmul/medikmu-backend/internal/doctors/store"
	emergencyhttp "github.com/sangmul/medikmu-backend/internal/emergency/http"
	emergencyservice "github.com/sangmul/medikmu-backend/internal/emergency/service"
	emergencystore "github.com/sangmul/medikmu-backend/internal/emergency/store"
	facilitiesservice "github.com/sangmul/medikmu-backend/internal/facilities/service"
	facilitiesstore "github.com/sangmul/medikmu-backend/internal/facilities/store"
	pharmacyservice "github.com/sangmul/medikmu-backend/internal/pharmacy/service"
	pharmacystore "github.com/sangmul/medikmu-backend/internal/pharmacy/store"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/idempotency"
)

// erStack wires the emergency module to the real pharmacy, billing and audit modules on pool, as main does.
func erStack(t *testing.T, pool *pgxpool.Pool, verify httpx.TokenVerifier) (*emergencyservice.Service, *billingservice.Service, http.Handler) {
	t.Helper()
	au := audit.NewPostgres(pool)
	stack := newClinicalStack(pool, au, nil)
	doctorsSvc := doctorsservice.New(doctorsstore.New(pool), au)
	facSvc := facilitiesservice.New(facilitiesstore.New(pool), au)
	billingSvc := billingservice.New(billingstore.New(pool), billingVisits{stack.appointments}, billingPatients{stack.patients}, billingFees{doctorsSvc}, au,
		billingservice.WithFacility(billingFacility{facSvc}))
	pharmacySvc := pharmacyservice.New(pharmacystore.New(pool), au)
	st := emergencystore.New(pool)
	svc := emergencyservice.New(st, emergencyPatients{stack.patients}, emergencyStaff{facSvc}, au,
		emergencyservice.WithMedication(st, emergencyPharmacy{pharmacySvc}, emergencyBilling{svc: billingSvc, patients: stack.patients}))
	return svc, billingSvc, httpx.NewRouter(config.Config{}, emergencyhttp.New(svc, verify, idempotency.NewMemory()).Mount)
}

func TestEmergencyMedicationEndToEnd(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	principals := map[string]authctx.Principal{}
	verify := func(token string) (authctx.Principal, error) {
		if p, ok := principals[token]; ok {
			return p, nil
		}
		return authctx.Principal{}, fmt.Errorf("unknown token")
	}
	svc, billingSvc, srv := erStack(t, pool, verify)

	one := func(q string, args ...any) string {
		var s string
		if err := pool.QueryRow(ctx, q, args...).Scan(&s); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return s
	}
	count := func(q string, args ...any) int {
		var n int
		if err := pool.QueryRow(ctx, q, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return n
	}
	exec := func(q string, args ...any) {
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	facility := func(name, kind string) string {
		return one(`INSERT INTO facilities (name, kind, address, city, phone) VALUES ($1, $2, 'Jl. A', 'Jakarta', '+62217000001') RETURNING id::text`, name, kind)
	}
	n := 0
	person := func(token, fac, role, name string) string {
		n++
		id := one(`INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', $2) RETURNING id::text`, fmt.Sprintf("er%d@x.test", n), name)
		exec(`INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, $3)`, id, fac, role)
		principals[token] = authctx.Principal{UserID: id, FacilityID: fac, Role: role}
		return id
	}
	facA, facB := facility("Klinik Sehat", "clinic"), facility("Klinik Lain", "clinic")
	apotek, solo := facility("Apotek Mandiri", "pharmacy"), facility("Praktik Mandiri", "solo_doctor")
	doc := person("doc", facA, "doctor", "dr. Hasan")
	nurse := person("nurse", facA, "nurse", "Ns. Wulan")
	nurse2 := person("nurse2", facA, "nurse", "Ns. Rani")
	person("staff", facA, "staff", "Staf")
	person("finance", facA, "finance", "Kasir")
	person("pharm", facA, "pharmacist", "apt. Sari")
	person("admin", facA, "admin", "Admin")
	person("docB", facB, "doctor", "dr. Lain")
	outsider := person("outsider", facB, "nurse", "Ns. Luar")
	person("docAp", apotek, "doctor", "dr. Apotek")
	person("docSolo", solo, "doctor", "dr. Solo")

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
	keyN := 0
	key := func() string { keyN++; return fmt.Sprintf("k-%d", keyN) }
	give := func(token, caseID, body string) (int, map[string]any) {
		return do("POST", "/api/v1/emergency/cases/"+caseID+"/medications", token, body, "Idempotency-Key", key())
	}

	// A registered BPJS patient and cases: one taken in, one waiting, one closed, and cases in the pharmacy and solo facilities.
	patient := one(`INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, bpjs_number, consent_at)
		VALUES ($1, 'RM-1', 'Budi Santoso', 'M', '1980-01-01', '0800', 'bpjs', '0001234567890', now()) RETURNING id::text`, facA)
	newCase := func(p authctx.Principal, patientID string) string {
		v, err := svc.Register(ctx, p, emergencyservice.RegisterInput{PatientID: patientID, Name: "Unknown male", Age: "about 40 years", Sex: "unknown", Arrival: "ambulance", Complaint: "Fracture of the left femur", Triage: 2})
		if err != nil {
			t.Fatal(err)
		}
		return v.Case.ID
	}
	seen := func(p authctx.Principal, id string) {
		if _, err := svc.Start(ctx, p, id); err != nil {
			t.Fatal(err)
		}
	}
	caseA := newCase(principals["nurse"], patient)
	seen(principals["doc"], caseA)
	caseWait := newCase(principals["nurse"], "")
	caseClosed := newCase(principals["nurse"], "")
	seen(principals["doc"], caseClosed)
	exec(`UPDATE er_cases SET status = 'discharged', closed_at = now(), outcome_kind = 'discharged', outcome_text = 'Home' WHERE id = $1`, caseClosed)
	caseAp := newCase(principals["docAp"], "")
	seen(principals["docAp"], caseAp)
	caseSolo := newCase(principals["docSolo"], "")
	seen(principals["docSolo"], caseSolo)

	// The catalogue: morphine (controlled, 75000) with two live batches, an expired one and a held one; salbutamol without a price; an inactive product.
	product := func(fac, name, strength, unit string, price int64, controlled bool, emergency bool, minStock int) string {
		kind := any(nil)
		if controlled {
			kind = "narcotic"
		}
		return one(`INSERT INTO products (facility_id, name, strength, grp, unit, price, min_stock, rx_only, controlled, controlled_kind, emergency)
			VALUES ($1, $2, $3, 'Emergency', $4, $5, $6, $7, $7, $8, $9) RETURNING id::text`, fac, name, strength, unit, price, minStock, controlled, kind, emergency)
	}
	batch := func(fac, prod, no, expiry string, qty int, cost int64) string {
		return one(`INSERT INTO batches (facility_id, product_id, batch_no, expiry, qty, unit_cost) VALUES ($1, $2, $3, $4::date, $5, $6) RETURNING id::text`, fac, prod, no, expiry, qty, cost)
	}
	morphine := product(facA, "Morphine injection", "10 mg / mL", "vial", 75000, true, true, 6)
	m1 := batch(facA, morphine, "MP-2407", "2029-06-30", 1, 38000)
	m2 := batch(facA, morphine, "MP-2501", "2030-06-30", 5, 40000)
	mExp := batch(facA, morphine, "MP-OLD", "2020-01-31", 3, 30000)
	mHeld := batch(facA, morphine, "MP-HOLD", "2029-01-31", 4, 30000)
	exec(`UPDATE batches SET quarantined_at = now(), quarantine_reason = 'recall' WHERE id = $1`, mHeld)
	salbutamol := product(facA, "Salbutamol inhaler", "100 mcg / puff", "inhaler", 0, false, true, 10)
	batch(facA, salbutamol, "SB-1", "2029-12-31", 7, 20000)
	paracetamol := product(facA, "Paracetamol infusion", "10 mg / mL", "bottle", 30000, false, false, 0)
	batch(facA, paracetamol, "PC-1", "2029-12-31", 50, 15000)
	inactive := product(facA, "Old drug", "", "unit", 1000, false, false, 0)
	batch(facA, inactive, "OD-1", "2029-12-31", 5, 100)
	exec(`UPDATE products SET active = false WHERE id = $1`, inactive)
	otherProd := product(facB, "Morphine injection", "10 mg / mL", "vial", 75000, true, true, 6)
	batch(facB, otherProd, "MPB-1", "2029-06-30", 9, 38000)
	exec(`UPDATE products SET price = 5000 WHERE id = $1`, salbutamol) // priced later in the no_price test only
	exec(`UPDATE products SET price = 0 WHERE id = $1`, salbutamol)
	stockOf := func(prod string) int {
		return count(`SELECT COALESCE(sum(qty), 0)::int FROM batches WHERE product_id = $1`, prod)
	}
	batchQty := func(id string) int { return count(`SELECT qty FROM batches WHERE id = $1`, id) }
	base := "/api/v1/emergency/cases/"
	body := func(prod string, qty int, extra string) string {
		return fmt.Sprintf(`{"product_id":"%s","qty":%d%s}`, prod, qty, extra)
	}

	// --- check order, one rung at a time ---
	if code, m := give("nurse", "0192ca00-0000-7000-8000-0000000000ff", body(morphine, 1, "")); code != 404 || errCode(m) != "case_not_found" {
		t.Fatalf("unknown case: %d %v", code, m)
	}
	if code, m := give("docAp", caseAp, body(morphine, 1, "")); code != 409 || errCode(m) != "no_clinic_pharmacy" {
		t.Fatalf("standalone pharmacy: %d %v", code, m)
	}
	if code, m := give("docSolo", caseSolo, body(morphine, 1, "")); code != 409 || errCode(m) != "no_clinic_pharmacy" {
		t.Fatalf("solo doctor: %d %v", code, m)
	}
	if code, m := give("nurse", caseClosed, body(morphine, 1, "")); code != 409 || errCode(m) != "case_closed" {
		t.Fatalf("closed: %d %v", code, m)
	}
	if code, m := give("nurse", caseWait, body(morphine, 1, "")); code != 409 || errCode(m) != "not_seen_yet" {
		t.Fatalf("waiting: %d %v", code, m)
	}
	for _, q := range []int{0, 1000, -1} {
		if code, m := give("nurse", caseA, body(morphine, q, "")); code != 422 || errCode(m) != "validation_failed" {
			t.Fatalf("qty %d: %d %v", q, code, m)
		}
	}
	for _, p := range []string{inactive, otherProd, "0192b000-0000-7000-8000-0000000000aa", "not-a-uuid"} {
		if code, m := give("nurse", caseA, body(p, 1, "")); code != 422 || errCode(m) != "product_not_found" {
			t.Fatalf("product %s: %d %v", p, code, m)
		}
	}
	if code, m := give("nurse", caseA, body(morphine, 1, "")); code != 409 || errCode(m) != "controlled_witness_required" {
		t.Fatalf("no witness: %d %v", code, m)
	}
	if code, m := give("nurse", caseA, body(morphine, 1, fmt.Sprintf(`,"witness_user_id":"%s"`, nurse))); code != 422 || errCode(m) != "witness_same_as_giver" {
		t.Fatalf("same witness: %d %v", code, m)
	}
	for who, w := range map[string]string{"staff": principals["staff"].UserID, "outsider": outsider, "ghost": "0192f000-0000-7000-8000-0000000000aa"} {
		if code, m := give("nurse", caseA, body(morphine, 1, fmt.Sprintf(`,"witness_user_id":"%s"`, w))); code != 422 || errCode(m) != "witness_invalid" {
			t.Fatalf("witness %s: %d %v", who, code, m)
		}
	}
	// Only 6 are sellable: the expired and the held batch do not count.
	code, m := give("nurse", caseA, body(morphine, 7, fmt.Sprintf(`,"witness_user_id":"%s"`, nurse2)))
	if d, _ := m["error"].(map[string]any)["details"].(map[string]any); code != 409 || errCode(m) != "insufficient_stock" || d["have"] != float64(6) || d["unit"] != "vial" {
		t.Fatalf("shortage: %d %v", code, m)
	}
	if code, m := give("nurse", caseA, body(salbutamol, 1, `,"charge":true`)); code != 422 || errCode(m) != "no_price" {
		t.Fatalf("no price: %d %v", code, m)
	}
	if stockOf(morphine) != 13 || stockOf(salbutamol) != 7 || count(`SELECT count(*) FROM er_medications`) != 0 || count(`SELECT count(*) FROM stock_movements WHERE type = 'dispense'`) != 0 {
		t.Fatalf("a refused request changed something")
	}
	if count(`SELECT count(*) FROM bills`) != 0 {
		t.Fatal("a refused request opened a bill")
	}
	// Roles.
	for _, tok := range []string{"staff", "finance", "pharm", "admin"} {
		if code, _ := give(tok, caseA, body(paracetamol, 1, "")); code != 403 {
			t.Fatalf("%s may not give: %d", tok, code)
		}
	}
	if code, m := do("POST", base+caseA+"/medications", "nurse", body(paracetamol, 1, "")); code != 400 || errCode(m) != "idempotency_key_missing" {
		t.Fatalf("missing key: %d %v", code, m)
	}

	// --- give 3 morphine with a witness and a charge: FEFO takes the 1 of the first batch and 2 of the second ---
	witnessed := fmt.Sprintf(`,"note":"Severe pain, left femur fracture","witness_user_id":"%s","charge":true`, nurse2)
	k := "give-morphine"
	code, m = do("POST", base+caseA+"/medications", "nurse", body(morphine, 3, witnessed), "Idempotency-Key", k)
	if code != 201 {
		t.Fatalf("give: %d %v", code, m)
	}
	med := m["medication"].(map[string]any)
	medID := med["id"].(string)
	allocs := med["allocations"].([]any)
	if len(allocs) != 2 || allocs[0].(map[string]any)["batch_id"] != m1 || allocs[0].(map[string]any)["qty"] != float64(1) || allocs[1].(map[string]any)["batch_id"] != m2 || allocs[1].(map[string]any)["qty"] != float64(2) {
		t.Fatalf("FEFO allocation: %v", allocs)
	}
	if med["unit_price"] != float64(75000) || med["witness"].(map[string]any)["user_id"] != nurse2 || med["by"].(map[string]any)["user_id"] != nurse || med["bill_line_id"] == nil || med["voided"] != nil {
		t.Fatalf("medication: %v", med)
	}
	bill := m["bill"].(map[string]any)
	if bill["status"] != "open" || bill["total"] != float64(225000) || bill["covered"] != float64(225000) || bill["payable"] != float64(0) || !strings.HasPrefix(bill["number"].(string), "BIL-") {
		t.Fatalf("bill (BPJS patient: covered): %v", bill)
	}
	if batchQty(m1) != 0 || batchQty(m2) != 3 || batchQty(mExp) != 3 || batchQty(mHeld) != 4 {
		t.Fatalf("batches after give: %d %d %d %d", batchQty(m1), batchQty(m2), batchQty(mExp), batchQty(mHeld))
	}
	number := one(`SELECT number FROM er_cases WHERE id = $1`, caseA)
	if c := count(`SELECT count(*) FROM stock_movements WHERE type = 'dispense' AND ref = $1 AND reason = 'Emergency use: Severe pain, left femur fracture' AND witness_user_id = $2`, number, nurse2); c != 2 {
		t.Fatalf("dispense movements: %d", c)
	}
	if got := one(`SELECT bills.visit_ref_type || ' ' || bill_lines.kind || ' ' || bill_lines.ref FROM bill_lines JOIN bills ON bills.id = bill_lines.bill_id WHERE bill_lines.id::text = $1`, med["bill_line_id"]); got != "er_case medicine "+number {
		t.Fatalf("bill line: %s", got)
	}
	if count(`SELECT count(*) FROM er_notes WHERE case_id = $1 AND text = 'Medicine: Morphine injection 10 mg / mL × 3 (Severe pain, left femur fracture).'`, caseA) != 1 {
		t.Fatal("case note missing")
	}
	if count(`SELECT count(*) FROM audit_logs WHERE action = 'emergency.medication.given' AND resource_id = $1`, caseA) != 1 {
		t.Fatal("give is not audited")
	}
	// A replay of the same key answers the same and takes no second dose.
	code2, again := do("POST", base+caseA+"/medications", "nurse", body(morphine, 3, witnessed), "Idempotency-Key", k)
	if code2 != 201 || again["medication"].(map[string]any)["id"] != medID || batchQty(m2) != 3 || count(`SELECT count(*) FROM er_medications`) != 1 {
		t.Fatalf("replay: %d %v", code2, again)
	}

	// --- reads ---
	code, m = do("GET", base+caseA+"/medications", "doc", "")
	if code != 200 || len(m["data"].([]any)) != 1 {
		t.Fatalf("list: %d %v", code, m)
	}
	if code, _ = do("GET", base+caseA+"/medications", "staff", ""); code != 403 {
		t.Fatalf("staff list: %d", code)
	}
	if code, _ = do("GET", base+caseA+"/medications?include_voided=maybe", "doc", ""); code != 422 {
		t.Fatalf("include_voided: %d", code)
	}
	code, m = do("GET", base+caseA+"/bill", "finance", "")
	if code != 200 || m["total"] != float64(225000) || m["owed"] != float64(0) || len(m["lines"].([]any)) != 1 {
		t.Fatalf("bill: %d %v", code, m)
	}

	// --- void: a nurse after the 15 minutes is refused; a held batch stays held when the units come back ---
	exec(`UPDATE er_medications SET at = now() - interval '20 minutes' WHERE id = $1`, medID)
	if code, m = do("POST", base+caseA+"/medications/"+medID+"/void", "nurse", `{"reason":"Given to the wrong patient"}`); code != 403 || errCode(m) != "void_window_passed" {
		t.Fatalf("late nurse void: %d %v", code, m)
	}
	if code, m = do("POST", base+caseA+"/medications/"+medID+"/void", "doc", `{"reason":"ab"}`); code != 422 || errCode(m) != "validation_failed" {
		t.Fatalf("short reason: %d %v", code, m)
	}
	if code, m = do("POST", base+caseA+"/medications/0192ca00-0000-7000-8000-0000000000ff/void", "doc", `{"reason":"Given to the wrong patient"}`); code != 404 || errCode(m) != "medication_not_found" {
		t.Fatalf("unknown medication: %d %v", code, m)
	}
	// The line is on a bill that was paid meanwhile: the void is refused and nothing moves.
	exec(`UPDATE bills SET status = 'paid', paid_at = now() WHERE visit_id = $1`, caseA)
	if code, m = do("POST", base+caseA+"/medications/"+medID+"/void", "doc", `{"reason":"Given to the wrong patient"}`); code != 409 || errCode(m) != "bill_paid" {
		t.Fatalf("paid bill: %d %v", code, m)
	}
	if batchQty(m1) != 0 || batchQty(m2) != 3 || count(`SELECT count(*) FROM stock_movements WHERE type = 'return'`) != 0 || count(`SELECT count(*) FROM er_medications WHERE voided_at IS NOT NULL`) != 0 {
		t.Fatal("a refused void changed something")
	}
	exec(`UPDATE bills SET status = 'open', paid_at = NULL WHERE visit_id = $1`, caseA)
	exec(`UPDATE batches SET quarantined_at = now(), quarantine_reason = 'recall' WHERE id = $1`, m1)
	code, m = do("POST", base+caseA+"/medications/"+medID+"/void", "doc", `{"reason":"Given to the wrong patient, not used"}`)
	if code != 200 {
		t.Fatalf("void: %d %v", code, m)
	}
	restored := m["restored"].([]any)
	if len(restored) != 2 || batchQty(m1) != 1 || batchQty(m2) != 5 {
		t.Fatalf("restored %v: %d %d", restored, batchQty(m1), batchQty(m2))
	}
	if count(`SELECT count(*) FROM batches WHERE id = $1 AND quarantined_at IS NOT NULL`, m1) != 1 {
		t.Fatal("quarantine was lost")
	}
	if c := count(`SELECT count(*) FROM stock_movements WHERE type = 'return' AND ref = $1 AND reason = 'Emergency use voided: Given to the wrong patient, not used' AND witness_user_id = $2 AND unit_cost IN (38000, 40000)`, number, nurse2); c != 2 {
		t.Fatalf("return movements: %d", c)
	}
	if count(`SELECT count(*) FROM bill_lines WHERE source_module = 'emergency'`) != 0 || count(`SELECT count(*) FROM er_notes WHERE case_id = $1 AND text LIKE 'Medicine voided: Morphine injection 10 mg / mL × 3 (Given%'`, caseA) != 1 {
		t.Fatal("bill line or note after void")
	}
	if count(`SELECT count(*) FROM audit_logs WHERE action = 'emergency.medication.voided'`) != 1 {
		t.Fatal("void is not audited")
	}
	if code, m = do("POST", base+caseA+"/medications/"+medID+"/void", "doc", `{"reason":"Given to the wrong patient"}`); code != 409 || errCode(m) != "already_voided" {
		t.Fatalf("second void: %d %v", code, m)
	}
	if _, l := do("GET", base+caseA+"/medications", "doc", ""); len(l["data"].([]any)) != 0 {
		t.Fatalf("voided medicine is listed: %v", l)
	}
	if _, l := do("GET", base+caseA+"/medications?include_voided=true", "doc", ""); len(l["data"].([]any)) != 1 {
		t.Fatalf("include_voided: %v", l)
	}

	// A nurse may void within the window, a billing failure leaves no deduction and a paid bill takes charges no more.
	exec(`UPDATE batches SET quarantined_at = NULL, quarantine_reason = NULL WHERE id = $1`, m1)
	code, m = give("nurse", caseA, body(paracetamol, 2, ""))
	if code != 201 || m["bill"] != nil || stockOf(paracetamol) != 48 {
		t.Fatalf("uncharged give: %d %v", code, m)
	}
	pid := m["medication"].(map[string]any)["id"].(string)
	if code, m = do("POST", base+caseA+"/medications/"+pid+"/void", "nurse", `{"reason":"Wrong bottle opened"}`); code != 200 || stockOf(paracetamol) != 50 {
		t.Fatalf("nurse void in window: %d %v", code, m)
	}
	exec(`UPDATE bills SET status = 'paid', paid_at = now() WHERE visit_id = $1`, caseA)
	before := stockOf(paracetamol)
	if code, m = give("nurse", caseA, body(paracetamol, 2, `,"charge":true`)); code != 409 || errCode(m) != "bill_closed" {
		t.Fatalf("paid bill: %d %v", code, m)
	}
	if stockOf(paracetamol) != before || count(`SELECT count(*) FROM er_medications WHERE product_id = $1`, paracetamol) != 1 {
		t.Fatal("a billing failure left a deduction")
	}
	if code, m = do("POST", base+caseA+"/charges", "nurse", `{"label":"Ambulance transfer","amount":350000,"qty":1}`, "Idempotency-Key", key()); code != 409 || errCode(m) != "bill_closed" {
		t.Fatalf("charge after payment: %d %v", code, m)
	}
	if code, m = give("nurse", caseA, body(paracetamol, 1, "")); code != 201 {
		t.Fatalf("uncharged give after payment: %d %v", code, m)
	}
	exec(`UPDATE bills SET status = 'open', paid_at = NULL WHERE visit_id = $1`, caseA)

	// --- charges and the bill ---
	for _, bad := range []string{`{"label":"","amount":1000,"qty":1}`, `{"label":"Oxygen","amount":0,"qty":1}`, `{"label":"Oxygen","amount":1000,"qty":100}`, `{"label":"Oxygen","amount":1000,"qty":1,"kind":"medicine"}`} {
		if code, m = do("POST", base+caseA+"/charges", "nurse", bad, "Idempotency-Key", key()); code != 422 || errCode(m) != "validation_failed" {
			t.Fatalf("charge %s: %d %v", bad, code, m)
		}
	}
	if code, m = do("POST", base+caseWait+"/charges", "nurse", `{"label":"Oxygen","amount":1000,"qty":1}`, "Idempotency-Key", key()); code != 409 || errCode(m) != "not_seen_yet" {
		t.Fatalf("charge before seen: %d %v", code, m)
	}
	if code, _ = do("POST", base+caseA+"/charges", "staff", `{"label":"Oxygen","amount":1000,"qty":1}`, "Idempotency-Key", key()); code != 403 {
		t.Fatalf("staff charge: %d", code)
	}
	ck := key()
	code, m = do("POST", base+caseA+"/charges", "finance", `{"label":"Observation bed, per hour","amount":75000,"qty":3,"kind":"other"}`, "Idempotency-Key", ck)
	line, _ := m["line"].(map[string]any)
	if code != 201 || line["label"] != "Observation bed, per hour × 3" || line["amount"] != float64(225000) || line["covered"] != true || line["ref"] != number || m["bill"].(map[string]any)["total"] != float64(225000) {
		t.Fatalf("charge: %d %v", code, m)
	}
	if code, m = do("POST", base+caseA+"/charges", "finance", `{"label":"Observation bed, per hour","amount":75000,"qty":3,"kind":"other"}`, "Idempotency-Key", ck); code != 201 || count(`SELECT count(*) FROM bill_lines WHERE ref = $1 AND kind = 'other'`, number) != 1 {
		t.Fatalf("charge replay: %d %v", code, m)
	}
	// Charges are still taken after the case closed while the bill is open.
	exec(`UPDATE er_cases SET status = 'discharged', closed_at = now(), outcome_kind = 'discharged', outcome_text = 'Home' WHERE id = $1`, caseA)
	if code, m = do("POST", base+caseA+"/charges", "nurse", `{"label":"ECG","amount":100000,"qty":1,"kind":"lab"}`, "Idempotency-Key", key()); code != 201 || m["bill"].(map[string]any)["total"] != float64(325000) {
		t.Fatalf("charge after close: %d %v", code, m)
	}
	code, m = do("GET", base+caseA+"/bill", "admin", "")
	if code != 200 || m["total"] != float64(325000) || len(m["lines"].([]any)) != 2 || m["bill"].(map[string]any)["status"] != "open" {
		t.Fatalf("bill: %d %v", code, m)
	}
	// The cashier pays through billing: owed is 0 afterwards.
	billID := m["bill"].(map[string]any)["id"].(string)
	if _, err := billingSvc.Pay(ctx, principals["admin"], billID, billingservice.PayInput{Key: "pay-1"}); err != nil {
		t.Fatalf("pay: %v", err)
	}
	if code, m = do("GET", base+caseA+"/bill", "nurse", ""); code != 200 || m["owed"] != float64(0) || m["bill"].(map[string]any)["status"] != "paid" {
		t.Fatalf("paid bill: %d %v", code, m)
	}
	if code, m = do("GET", base+caseWait+"/bill", "nurse", ""); code != 200 || m["bill"] != nil || m["owed"] != float64(0) {
		t.Fatalf("no bill yet: %d %v", code, m)
	}

	// --- the drug board and the services ---
	code, m = do("GET", "/api/v1/emergency/stock", "pharm", "")
	rows, _ := m["data"].([]any)
	if code != 200 || len(rows) != 2 {
		t.Fatalf("stock: %d %v", code, m)
	}
	mo := rows[0].(map[string]any)
	if mo["name"] != "Morphine injection" || mo["qty"] != float64(6) || mo["controlled"] != true || mo["expired_qty"] != float64(3) || mo["status"] != "ok" || mo["nearest_expiry"] != "2029-06-30" || mo["expiring_soon"] != false {
		t.Fatalf("morphine row: %v", mo)
	}
	if sb := rows[1].(map[string]any); sb["name"] != "Salbutamol inhaler" || sb["status"] != "low" || sb["qty"] != float64(7) {
		t.Fatalf("salbutamol row: %v", sb)
	}
	exec(`UPDATE batches SET expiry = current_date + 30 WHERE id = $1`, m1)
	if _, m = do("GET", "/api/v1/emergency/stock", "doc", ""); m["data"].([]any)[0].(map[string]any)["expiring_soon"] != true {
		t.Fatalf("expiring soon: %v", m)
	}
	if code, _ = do("GET", "/api/v1/emergency/stock", "finance", ""); code != 403 {
		t.Fatalf("finance stock: %d", code)
	}
	if code, m = do("GET", "/api/v1/emergency/stock", "docAp", ""); code != 409 || errCode(m) != "no_clinic_pharmacy" {
		t.Fatalf("stock without clinic pharmacy: %d %v", code, m)
	}
	exec(`UPDATE er_cases SET obs_started_at = now() - interval '2 hours 10 minutes', closed_at = NULL, status = 'in_treatment' WHERE id = $1`, caseA)
	code, m = do("GET", "/api/v1/emergency/services?case_id="+caseA, "nurse", "")
	if code != 200 || m["observed_hours"] != float64(3) || len(m["data"].([]any)) != 8 || m["data"].([]any)[1].(map[string]any)["per_hour"] != true {
		t.Fatalf("services: %d %v", code, m)
	}
	if _, m = do("GET", "/api/v1/emergency/services", "finance", ""); m["observed_hours"] != float64(1) {
		t.Fatalf("services without case: %v", m)
	}
	if code, _ = do("GET", "/api/v1/emergency/services", "pharm", ""); code != 403 {
		t.Fatalf("pharmacist services: %d", code)
	}

	// --- facility isolation ---
	for _, req := range [][3]string{{"GET", base + caseA + "/medications", ""}, {"GET", base + caseA + "/bill", ""}, {"POST", base + caseA + "/charges", `{"label":"Oxygen","amount":1000,"qty":1}`},
		{"POST", base + caseA + "/medications/" + medID + "/void", `{"reason":"not mine"}`}, {"POST", base + caseA + "/medications", body(otherProd, 1, "")}} {
		code, m := do(req[0], req[1], "docB", req[2], "Idempotency-Key", key())
		if code != 404 || errCode(m) != "case_not_found" {
			t.Fatalf("isolation %s %s: %d %v", req[0], req[1], code, m)
		}
	}
	if batchQty(batchOf(t, ctx, pool, otherProd)) != 9 {
		t.Fatal("other facility's stock changed")
	}
	_ = doc
}

func batchOf(t *testing.T, ctx context.Context, pool *pgxpool.Pool, product string) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM batches WHERE product_id = $1 LIMIT 1`, product).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// TestEmergencyMedicationSmallPool gives, voids and charges concurrently on a pool of two connections. A request that held a transaction
// while asking the pool for a second connection (stock, bill or audit) would deadlock here.
func TestEmergencyMedicationSmallPool(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	cfg := pool.Config()
	cfg.MaxConns = 2
	small, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(small.Close)
	principals := map[string]authctx.Principal{}
	verify := func(token string) (authctx.Principal, error) { return principals[token], nil }
	_, _, srv := erStack(t, small, verify)
	one := func(q string, args ...any) string {
		var s string
		if err := pool.QueryRow(ctx, q, args...).Scan(&s); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return s
	}
	fac := one(`INSERT INTO facilities (name, kind, address, city, phone) VALUES ('Klinik', 'clinic', 'Jl. A', 'Jakarta', '+62217000001') RETURNING id::text`)
	user := one(`INSERT INTO users (email, password_hash, full_name) VALUES ('pool@x.test', 'x', 'dr. Pool') RETURNING id::text`)
	if _, err := pool.Exec(ctx, `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, 'doctor')`, user, fac); err != nil {
		t.Fatal(err)
	}
	principals["t"] = authctx.Principal{UserID: user, FacilityID: fac, Role: "doctor"}
	prod := one(`INSERT INTO products (facility_id, name, strength, grp, unit, price, emergency) VALUES ($1, 'Ketorolac', '30 mg', 'Analgesic', 'vial', 20000, true) RETURNING id::text`, fac)
	one(`INSERT INTO batches (facility_id, product_id, batch_no, expiry, qty, unit_cost) VALUES ($1, $2, 'K-1', '2030-01-01', 5, 9000) RETURNING id::text`, fac, prod)
	const cases = 4
	var ids [cases]string
	for i := range ids {
		ids[i] = one(`INSERT INTO er_cases (facility_id, number, name, sex, arrived_at, arrival, complaint, triage, status, seen_at, attended_by, attended_name, created_by)
			VALUES ($1, $2, 'Unknown male', 'unknown', now(), 'walk_in', 'Pain', 3, 'in_treatment', now(), $3, 'dr. Pool', $3) RETURNING id::text`, fac, fmt.Sprintf("ER-26-%03d", i+1), user)
	}

	call := func(path, body, key string) int {
		req := httptest.NewRequest("POST", path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer t")
		req.Header.Set("Idempotency-Key", key)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec.Code
	}
	var wg sync.WaitGroup
	done := make(chan struct{})
	codes := make(chan int, 64)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c := ids[i%cases]
			codes <- call("/api/v1/emergency/cases/"+c+"/medications", fmt.Sprintf(`{"product_id":"%s","qty":1,"charge":true}`, prod), fmt.Sprintf("g-%d", i))
			codes <- call("/api/v1/emergency/cases/"+c+"/charges", `{"label":"Oxygen, per hour","amount":60000,"qty":2}`, fmt.Sprintf("c-%d", i))
		}(i)
	}
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("deadlock: requests did not finish on a pool of two connections")
	}
	close(codes)
	gave, shortage := 0, 0
	for c := range codes {
		switch c {
		case 201:
			gave++
		case 409:
			shortage++
		default:
			t.Fatalf("unexpected status %d", c)
		}
	}
	var left, given, lines int
	_ = pool.QueryRow(ctx, `SELECT COALESCE(sum(qty), 0)::int FROM batches WHERE product_id = $1`, prod).Scan(&left)
	_ = pool.QueryRow(ctx, `SELECT COALESCE(sum(qty), 0)::int FROM er_medications WHERE product_id = $1`, prod).Scan(&given)
	_ = pool.QueryRow(ctx, `SELECT count(*)::int FROM bill_lines WHERE source_module = 'emergency'`).Scan(&lines)
	if left != 0 || given != 5 || lines != 5 || left+given != 5 {
		t.Fatalf("stock %d left, %d given, %d bill lines (statuses: %d created, %d refused)", left, given, lines, gave, shortage)
	}
	if shortage != 7 {
		t.Fatalf("12 gives of 5 units: %d refused", shortage)
	}
}
