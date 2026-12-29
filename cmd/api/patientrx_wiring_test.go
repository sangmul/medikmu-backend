package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	linkshttp "github.com/sangmul/medikmu-backend/internal/links/http"
	patientviewhttp "github.com/sangmul/medikmu-backend/internal/patientview/http"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// TestPatientPrescriptionsEndToEnd wires the patient app's prescriptions and medicines as main does, on a real database.
func TestPatientPrescriptionsEndToEnd(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	au := audit.NewPostgres(pool)
	stack := newClinicalStack(pool, au, nil)
	principals := map[string]authctx.Principal{}
	verify := func(token string) (authctx.Principal, error) {
		if p, ok := principals[token]; ok {
			return p, nil
		}
		return authctx.Principal{}, fmt.Errorf("unknown token")
	}
	srv := httpx.NewRouter(config.Config{},
		linkshttp.New(stack.links, verify).Mount,
		patientviewhttp.New(stack.view, verify, patientviewhttp.WithDoseLimiter(httpx.NewLimiter(600, 600))).Mount)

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
	fac := one(`INSERT INTO facilities (name, kind, address, timezone) VALUES ('Klinik Sehat Bersama', 'clinic', 'Jl. Kemang', 'Asia/Jakarta') RETURNING id::text`)
	pharm := one(`INSERT INTO facilities (name, kind, address, phone, timezone) VALUES ('Klinik Pharmacy, Kemang', 'pharmacy', 'Jl. Kemang Raya 12', '+62217123457', 'Asia/Jakarta') RETURNING id::text`)
	doc := one(`INSERT INTO users (email, password_hash, full_name) VALUES ('doc@x.test', 'x', 'dr. Anindya Prameswari, Sp.A') RETURNING id::text`)
	exec(`INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, 'doctor')`, doc, fac)
	account := func(token string) (user, member string) {
		user = one(`INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', 'Pengguna') RETURNING id::text`, token+"@x.test")
		member = one(`INSERT INTO family_members (user_id, full_name, relation, sex, birth_date) VALUES ($1, 'Salsabila Nur', 'child', 'F', '2024-08-14') RETURNING id::text`, user)
		principals[token] = authctx.Principal{UserID: user}
		return user, member
	}
	userA, memA := account("a")
	_, memB := account("b")
	patient := one(`INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, consent_at)
		VALUES ($1, 'RM-000231', 'Salsabila Nur', 'F', '2024-08-14', '081234565566', 'private', now()) RETURNING id::text`, fac)
	other := one(`INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, consent_at)
		VALUES ($1, 'RM-000999', 'Orang Lain', 'M', '1990-01-01', '08120000', 'private', now()) RETURNING id::text`, fac)
	exec(`INSERT INTO patient_links (family_member_id, patient_id, facility_id, user_id, created_via, consent_at, consent_version)
		VALUES ($1, $2, $3, $4, 'claim', now(), 'link-v1')`, memA, patient, fac, userA)
	exec(`INSERT INTO medicines (code, name, strength, medicine_group, form, active_ingredient, default_dose, default_frequency, default_duration, default_quantity, controlled)
		VALUES ('DIAZEPAM', 'Diazepam', '2 mg', 'psychotropic', 'tablet', 'diazepam', '1 tablet', 'bila perlu', 'As needed', '10 tablet', true)`)

	// A signed prescription's lines cannot change, so each starts as a draft, gets its lines and is signed afterwards.
	type pending struct {
		id, patient, status string
		ageDays             int
		dest                bool
	}
	var toSign []pending
	rx := func(p, status string, ageDays int, dest bool) string {
		id := one(`INSERT INTO prescriptions (facility_id, patient_id, doctor_user_id, status, created_at, updated_at) VALUES ($1, $2, $3, 'draft', now(), now()) RETURNING id::text`, fac, p, doc)
		toSign = append(toSign, pending{id, p, status, ageDays, dest})
		return id
	}
	sign := func() {
		for i, r := range toSign {
			signed := time.Now().AddDate(0, 0, -r.ageDays)
			var voided, voidedBy, reason any
			if r.status == "void" {
				voided, voidedBy, reason = signed, doc, "Salah resep"
			}
			dest := r.dest || r.status == "collected" || r.status == "ready_for_pickup" // past the pharmacy: always addressed to one
			kind, ph, pn := any("paper"), any(nil), any(nil)
			if dest {
				kind, ph, pn = "pharmacy", pharm, "Klinik Pharmacy, Kemang"
			}
			exec(`UPDATE prescriptions SET number = $2, status = $3, destination_kind = $4, pharmacy_facility_id = $5, pharmacy_name = $6, signed_at = $7,
					voided_at = $8, voided_by = $9, void_reason = $10, created_at = $7, updated_at = $7,
					sent_at = CASE WHEN $4 = 'pharmacy' THEN $7::timestamptz END, collected_at = CASE WHEN $3 = 'collected' THEN $7::timestamptz END,
					collected_by_kind = CASE WHEN $3 = 'collected' THEN 'patient_or_guardian' END WHERE id = $1`,
				r.id, fmt.Sprintf("RX-26-%06d", i+1), r.status, kind, ph, pn, signed, voided, voidedBy, reason)
		}
	}
	item := func(rxID string, pos int, code any, name, dose, freq, duration, instr string, perDay any) string {
		return one(`INSERT INTO prescription_items (prescription_id, facility_id, position, medicine_code, name, dose, frequency, doses_per_day, duration, quantity, instructions)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, '1 botol', $10) RETURNING id::text`, rxID, fac, pos, code, name, dose, freq, perDay, duration, instr)
	}
	rxMain := rx(patient, "ready_for_pickup", 1, true)
	para := item(rxMain, 0, nil, "Paracetamol syrup", "5 mL", "3x sehari bila perlu", "3 hari", "Sesudah makan", nil)
	cetir := item(rxMain, 1, nil, "Cetirizine syrup", "2,5 mL", "1x sehari (malam)", "5 hari", "Malam hari", nil)
	rxOld := rx(patient, "collected", 60, false) // expired for refill, collected
	item(rxOld, 0, nil, "Amoxicillin", "5 mL", "3x sehari", "7 hari", "", nil)
	rxVoid := rx(patient, "void", 2, false)
	item(rxVoid, 0, nil, "Ibuprofen", "5 mL", "3x sehari", "3 hari", "", nil)
	rxControlled := rx(patient, "collected", 3, false)
	item(rxControlled, 0, "DIAZEPAM", "Diazepam", "1 tablet", "bila perlu", "As needed", "", nil)
	rxDraft := one(`INSERT INTO prescriptions (facility_id, patient_id, doctor_user_id, status, created_at, updated_at) VALUES ($1, $2, $3, 'draft', now(), now()) RETURNING id::text`, fac, patient, doc)
	rxOther := rx(other, "collected", 1, false)
	item(rxOther, 0, nil, "Obat orang lain", "1", "2x sehari", "3 hari", "", nil)
	sign()

	do := func(method, path, token string, body any) (int, map[string]any, string, map[string][]string) {
		raw := ""
		if body != nil {
			b, _ := json.Marshal(body)
			raw = string(b)
		}
		req := httptest.NewRequest(method, path, strings.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		var m map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &m)
		return rec.Code, m, rec.Body.String(), rec.Header()
	}
	errCode := func(m map[string]any) string {
		e, _ := m["error"].(map[string]any)
		c, _ := e["code"].(string)
		return c
	}

	// --- list and detail ---
	code, m, raw, h := do("GET", "/api/v1/me/prescriptions?family_member_id="+memA, "a", nil)
	if code != 200 || h["Cache-Control"][0] != "no-store" {
		t.Fatalf("list: %d %s", code, raw)
	}
	data := m["data"].([]any)
	if len(data) != 4 {
		t.Fatalf("want 4 prescriptions (no draft, none of another patient): %s", raw)
	}
	for _, banned := range []string{rxDraft, rxOther, "Obat orang lain", "RM-000231", "RM-000999"} {
		if strings.Contains(raw, banned) {
			t.Errorf("list leaks %q", banned)
		}
	}
	first := data[0].(map[string]any)
	pharmacy := first["pharmacy"].(map[string]any)
	if first["id"] != rxMain || first["status"] != "ready_to_collect" || first["items_count"] != float64(2) || pharmacy["name"] != "Klinik Pharmacy, Kemang" ||
		pharmacy["address"] != "Jl. Kemang Raya 12" || pharmacy["phone"] != "+62217123457" || first["facility"].(map[string]any)["name"] != "Klinik Sehat Bersama" {
		t.Errorf("first: %v", first)
	}
	statuses := map[string]string{}
	for _, d := range data {
		row := d.(map[string]any)
		statuses[row["id"].(string)] = row["status"].(string)
	}
	if statuses[rxOld] != "expired" && statuses[rxOld] != "collected" || statuses[rxVoid] != "cancelled" {
		t.Errorf("statuses: %v", statuses)
	}
	if _, m, _, _ := do("GET", "/api/v1/me/prescriptions?family_member_id="+memA+"&status=active", "a", nil); len(m["data"].([]any)) != 1 {
		t.Errorf("active: %v", m)
	}
	if code, m, _, _ := do("GET", "/api/v1/me/prescriptions?family_member_id="+memB, "a", nil); code != 404 || errCode(m) != "family_member_not_found" {
		t.Errorf("foreign member: %d %v", code, m)
	}
	code, m, raw, _ = do("GET", "/api/v1/me/prescriptions/"+rxMain, "a", nil)
	if code != 200 || !strings.HasPrefix(m["qr_payload"].(string), "medikmu:rx:RX-26-000001:") {
		t.Fatalf("detail: %d %s", code, raw)
	}
	items := m["items"].([]any)
	if len(items) != 2 || items[0].(map[string]any)["as_needed"] != true || items[0].(map[string]any)["duration_days"] != float64(3) || items[1].(map[string]any)["as_needed"] != false {
		t.Errorf("items: %v", items)
	}
	for _, c := range []struct{ id, token string }{{rxOther, "a"}, {rxMain, "b"}, {rxDraft, "a"}} {
		if code, m, _, _ := do("GET", "/api/v1/me/prescriptions/"+c.id, c.token, nil); code != 404 || errCode(m) != "prescription_not_found" {
			t.Errorf("%s as %s: %d %v", c.id, c.token, code, m)
		}
	}
	req := httptest.NewRequest("GET", "/api/v1/me/prescriptions/"+rxMain+"/pdf", nil)
	req.Header.Set("Authorization", "Bearer a")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.HasPrefix(rec.Body.String(), "%PDF") || rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("pdf: %d", rec.Code)
	}
	if code, m, _, _ := do("GET", "/api/v1/me/prescriptions/"+rxVoid+"/pdf", "a", nil); code != 409 || errCode(m) != "pdf_not_ready" {
		t.Errorf("void pdf: %d %v", code, m)
	}

	// --- refill ---
	if code, m, _, _ := do("POST", "/api/v1/me/prescriptions/"+rxControlled+"/refill-requests", "a", map[string]any{"note": "x"}); code != 409 || errCode(m) != "refill_not_allowed" {
		t.Errorf("controlled refill: %d %v", code, m)
	}
	if code, m, _, _ := do("POST", "/api/v1/me/prescriptions/"+rxVoid+"/refill-requests", "a", map[string]any{}); code != 409 || errCode(m) != "refill_not_allowed" {
		t.Errorf("cancelled refill: %d %v", code, m)
	}
	if code, m, _, _ := do("POST", "/api/v1/me/prescriptions/"+rxOld+"/refill-requests", "a", map[string]any{}); code != 409 || errCode(m) != "refill_not_allowed" {
		t.Errorf("expired refill: %d %v", code, m)
	}
	code, m, raw, _ = do("POST", "/api/v1/me/prescriptions/"+rxMain+"/refill-requests", "a", map[string]any{"note": "Sirup sisa sedikit", "pharmacy_pickup": true})
	if code != 201 || m["status"] != "pending" || m["prescription_id"] != rxMain {
		t.Fatalf("refill: %d %s", code, raw)
	}
	if code, m, _, _ := do("POST", "/api/v1/me/prescriptions/"+rxMain+"/refill-requests", "a", map[string]any{}); code != 409 || errCode(m) != "refill_pending" {
		t.Errorf("second refill: %d %v", code, m)
	}
	if code, m, _, _ := do("POST", "/api/v1/me/prescriptions/"+rxMain+"/refill-requests", "b", map[string]any{}); code != 404 || errCode(m) != "prescription_not_found" {
		t.Errorf("refill as stranger: %d %v", code, m)
	}
	if code, _, _, _ := do("POST", "/api/v1/me/prescriptions/"+rxMain+"/refill-requests", "a", map[string]any{"note": strings.Repeat("x", 400)}); code != 422 && code != 409 {
		t.Errorf("long note: %d", code)
	}

	// --- medicines of the day ---
	issued := first["issued_on"].(string)
	code, m, raw, _ = do("GET", "/api/v1/me/medications?family_member_id="+memA+"&date="+issued, "a", nil)
	doses := m["doses"].([]any)
	if code != 200 || len(doses) != 3 { // paracetamol: as needed, one entry; cetirizine: 1x night; diazepam: as needed; the 60 day old one is out of course
		t.Fatalf("medications: %d %s", code, raw)
	}
	var paraDose, cetirDose map[string]any
	for _, d := range doses {
		dm := d.(map[string]any)
		switch dm["prescription_item_id"] {
		case para:
			paraDose = dm
		case cetir:
			cetirDose = dm
		}
	}
	if paraDose == nil || cetirDose == nil || cetirDose["time"] != "19:00" || cetirDose["course_day"] != float64(1) || cetirDose["course_days"] != float64(5) || paraDose["as_needed"] != true {
		t.Errorf("doses: %v", doses)
	}
	if m["summary"].(map[string]any)["taken"] != float64(0) || m["active_prescription"].(map[string]any)["code"] != "RX-26-000001" ||
		m["reminders"].(map[string]any)["enabled"] != false || m["reminders"].(map[string]any)["lead_minutes"] != float64(10) {
		t.Errorf("summary/active/reminders: %s", raw)
	}
	doseID := cetirDose["id"].(string)
	taken := func(token, member, id string, v bool) (int, map[string]any) {
		code, m, _, _ := do("PUT", "/api/v1/me/medications/doses/"+id+"/taken", token, map[string]any{"family_member_id": member, "taken": v, "taken_at": time.Now().UTC().Format(time.RFC3339)})
		return code, m
	}
	for i := 0; i < 2; i++ { // idempotent
		if code, m := taken("a", memA, doseID, true); code != 200 || m["taken"] != true || m["taken_at"] == nil {
			t.Fatalf("taken %d: %d %v", i, code, m)
		}
	}
	if _, m, _, _ := do("GET", "/api/v1/me/medications?family_member_id="+memA+"&date="+issued, "a", nil); m["summary"].(map[string]any)["taken"] != float64(1) {
		t.Errorf("summary after taken: %v", m["summary"])
	}
	if code, m := taken("a", memA, doseID, false); code != 200 || m["taken"] != false || m["taken_at"] != nil {
		t.Errorf("untake: %d %v", code, m)
	}
	if code, m := taken("b", memB, doseID, true); code != 404 || errCode(m) != "dose_not_found" {
		t.Errorf("another account's dose: %d %v", code, m)
	}
	if code, m := taken("a", memB, doseID, true); code != 404 || errCode(m) != "family_member_not_found" {
		t.Errorf("another account's member: %d %v", code, m)
	}
	outside := strings.Replace(doseID, strings.ReplaceAll(issued, "-", ""), time.Now().AddDate(0, 0, 40).Format("20060102"), 1)
	if code, m := taken("a", memA, outside, true); code != 409 || errCode(m) != "dose_out_of_course" {
		t.Errorf("out of course: %d %v", code, m)
	}
	if code, m := taken("a", memA, "junk", true); code != 404 || errCode(m) != "dose_not_found" {
		t.Errorf("junk dose: %d %v", code, m)
	}
	future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	if code, _, _, _ := do("PUT", "/api/v1/me/medications/doses/"+doseID+"/taken", "a", map[string]any{"family_member_id": memA, "taken": true, "taken_at": future}); code != 422 {
		t.Errorf("future taken_at: %d", code)
	}
	if code, m, _, _ := do("GET", "/api/v1/me/medications?family_member_id="+memA+"&date=2026-13-45", "a", nil); code != 422 {
		t.Errorf("bad date: %d %v", code, m)
	}

	// --- reminders ---
	if code, m, _, _ := do("PUT", "/api/v1/me/medications/reminders", "a", map[string]any{"family_member_id": memA, "enabled": true, "lead_minutes": 15}); code != 200 || m["lead_minutes"] != float64(15) {
		t.Errorf("reminders: %d %v", code, m)
	}
	if _, m, _, _ := do("GET", "/api/v1/me/medications?family_member_id="+memA+"&date="+issued, "a", nil); m["reminders"].(map[string]any)["enabled"] != true {
		t.Errorf("reminders not kept: %v", m["reminders"])
	}
	if code, _, _, _ := do("PUT", "/api/v1/me/medications/reminders", "a", map[string]any{"family_member_id": memA, "enabled": true, "lead_minutes": 500}); code != 422 {
		t.Errorf("lead 500: %d", code)
	}

	// --- audit: reads and the refill are audited, the dose toggle is not, and no medicine names are in it ---
	var cnt = func(action string) int {
		var c int
		_ = pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE actor_role = 'patient' AND action = $1`, action).Scan(&c)
		return c
	}
	for _, a := range []string{"prescription.list", "prescription.view", "prescription.export", "refill.request", "medication.view"} {
		if cnt(a) == 0 {
			t.Errorf("no audit row for %s", a)
		}
	}
	var meta string
	_ = pool.QueryRow(ctx, `SELECT string_agg(coalesce(metadata::text, ''), ' ') FROM audit_logs WHERE actor_role = 'patient'`).Scan(&meta)
	for _, banned := range []string{"Paracetamol", "Sirup sisa", "Cetirizine"} {
		if strings.Contains(meta, banned) {
			t.Errorf("audit holds %q", banned)
		}
	}
}
