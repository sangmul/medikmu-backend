package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	linkshttp "github.com/sangmul/medikmu-backend/internal/links/http"
	patientviewhttp "github.com/sangmul/medikmu-backend/internal/patientview/http"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// TestPatientViewEndToEnd wires the patient app's record views as main does, on a real database: a family member linked to
// one facility sees that facility's vitals, visits and reviewed lab results, and never anyone else's.
func TestPatientViewEndToEnd(t *testing.T) {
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
		patientviewhttp.New(stack.view, verify).Mount)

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
	facA := one(`INSERT INTO facilities (name, kind, address, timezone) VALUES ('Klinik Sehat Bersama', 'clinic', 'Jl. Kemang', 'Asia/Jakarta') RETURNING id::text`)
	facB := one(`INSERT INTO facilities (name, kind, address, timezone) VALUES ('Klinik Lain', 'clinic', 'Jl. Lain', 'Asia/Jakarta') RETURNING id::text`)
	doc := one(`INSERT INTO users (email, password_hash, full_name) VALUES ('doc@x.test', 'x', 'dr. Anindya Prameswari, Sp.A') RETURNING id::text`)
	exec(`INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, 'doctor')`, doc, facA)
	account := func(token string) (user, member string) {
		user = one(`INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', 'Pengguna') RETURNING id::text`, token+"@x.test")
		member = one(`INSERT INTO family_members (user_id, full_name, relation, sex, birth_date) VALUES ($1, 'Salsabila Nur', 'child', 'F', '2024-08-14') RETURNING id::text`, user)
		principals[token] = authctx.Principal{UserID: user}
		return user, member
	}
	userA, memA := account("a")
	_, memB := account("b")
	userC, memC := account("c") // a member without any link
	_ = userC
	patient := one(`INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, consent_at, allergies, conditions)
		VALUES ($1, 'RM-000231', 'Salsabila Nur', 'F', '2024-08-14', '081234565566', 'private', now(), ARRAY['Penisilin'], ARRAY['Asma']) RETURNING id::text`, facA)
	other := one(`INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, consent_at, allergies)
		VALUES ($1, 'RM-000999', 'Orang Lain', 'M', '1990-01-01', '08120000', 'private', now(), ARRAY['Udang']) RETURNING id::text`, facA)
	exec(`INSERT INTO patient_links (family_member_id, patient_id, facility_id, user_id, created_via, consent_at, consent_version)
		VALUES ($1, $2, $3, $4, 'claim', now(), 'link-v1')`, memA, patient, facA, userA)

	visit := func(p, at, status string) string {
		return one(`INSERT INTO appointments (facility_id, doctor_user_id, patient_id, starts_at, minutes, status, reason)
			VALUES ($1, $2, $3, $4::timestamptz, 30, $5, 'Kontrol rutin') RETURNING id::text`, facA, doc, p, at, status)
	}
	v1, v2 := visit(patient, "2026-10-01T02:00:00Z", "done"), visit(patient, "2026-11-20T02:00:00Z", "done")
	visit(patient, "2026-12-30T02:00:00Z", "booked") // not completed: not history
	vOther := visit(other, "2026-11-25T02:00:00Z", "done")
	vitals := func(v, p, at string, weight float64, sys int) {
		exec(`INSERT INTO visit_vitals (facility_id, appointment_id, patient_id, weight_kg, height_cm, bp_sys, bp_dia, temp_c, measured_at)
			VALUES ($1, $2, $3, $4, 95.5, $5, 70, 36.8, $6::timestamptz)`, facA, v, p, weight, sys, at)
	}
	vitals(v1, patient, "2026-10-01T02:10:00Z", 13.0, 100)
	vitals(v2, patient, "2026-11-20T02:10:00Z", 13.4, 104)
	vitals(vOther, other, "2026-11-25T02:10:00Z", 80, 120)

	order := func(p string) string {
		return one(`INSERT INTO lab_orders (facility_id, order_number, patient_id, ordered_by, priority, destination, ordered_at)
			VALUES ($1, 'LO-'||substr(gen_random_uuid()::text, 1, 6), $2, $3, 'routine', 'internal', now()) RETURNING id::text`, facA, p, doc)
	}
	result := func(p, test, acc, values string, reviewed bool) string {
		id := one(`INSERT INTO lab_results (facility_id, order_id, patient_id, test_code, accession, status, flag, result_values, collected_at, resulted_at, entered_at,
				reviewed_by, reviewed_at, interpretation)
			VALUES ($1, $2, $3, $4, $5, 'resulted', 'abnormal', $6::jsonb, '2026-11-20T02:30:00Z', '2026-11-20T08:00:00Z', '2026-11-20T08:00:00Z',
				CASE WHEN $7 THEN $8::uuid END, CASE WHEN $7 THEN now() END, CASE WHEN $7 THEN 'Perbanyak minum.' ELSE '' END) RETURNING id::text`,
			facA, order(p), p, test, acc, values, reviewed, doc)
		return id
	}
	cbc := `[{"analyte_code":"HGB","name":"Hemoglobin","value":10.5,"unit":"g/dL","ref_low":11,"ref_high":14,"flag":"low"},
		{"analyte_code":"WBC","name":"White blood cells","value":14,"unit":"x10^3/uL","ref_low":6,"ref_high":14,"flag":"normal"}]`
	labOK := result(patient, "CBC", "A-1", cbc, true)
	labUnreviewed := result(patient, "CBC", "A-2", cbc, false)
	labOther := result(other, "CBC", "A-3", cbc, true)

	do := func(path, token string) (int, map[string]any, string, map[string][]string) {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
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
	actions := func() []string {
		rows, err := pool.Query(ctx, `SELECT action FROM audit_logs WHERE actor_role = 'patient' ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var a string
			_ = rows.Scan(&a)
			out = append(out, a)
		}
		return out
	}

	// --- records ---
	code, m, raw, h := do("/api/v1/me/records?family_member_id="+memA, "a")
	if code != 200 || h["Cache-Control"][0] != "no-store" {
		t.Fatalf("records: %d %s", code, raw)
	}
	lv, _ := m["latest_vitals"].(map[string]any)
	if lv["weight_kg"] != 13.4 || lv["weight_delta_kg"] != 0.4 || lv["height_cm"] != 95.5 {
		t.Errorf("latest vitals: %v", lv)
	}
	if len(m["allergies"].([]any)) != 1 || len(m["conditions"].([]any)) != 1 || len(m["history"].([]any)) != 2 || len(m["links"].([]any)) != 1 {
		t.Errorf("records body: %s", raw)
	}
	docs := m["documents"].([]any)
	if len(docs) != 1 || docs[0].(map[string]any)["lab_result_id"] != labOK {
		t.Errorf("documents must list the reviewed result only: %s", raw)
	}
	for _, banned := range []string{"Udang", "RM-000999", "Orang Lain", other, labOther, labUnreviewed, "Perbanyak"} {
		if strings.Contains(raw, banned) {
			t.Errorf("records leak %q", banned)
		}
	}
	// A member without links: 200 with empty collections. Someone else's member: 404.
	code, m, raw, _ = do("/api/v1/me/records?family_member_id="+memC, "c")
	if code != 200 || m["latest_vitals"] != nil || len(m["history"].([]any)) != 0 || len(m["allergies"].([]any)) != 0 {
		t.Errorf("unlinked member: %d %s", code, raw)
	}
	if code, m, _, _ := do("/api/v1/me/records?family_member_id="+memB, "a"); code != 404 || errCode(m) != "family_member_not_found" {
		t.Errorf("foreign member: %d %v", code, m)
	}
	if code, _, _, _ := do("/api/v1/me/records", "a"); code != 422 {
		t.Errorf("missing member: %d", code)
	}
	if code, _, _, _ := do("/api/v1/me/records?family_member_id="+memA, "nobody"); code != 401 {
		t.Errorf("unauthenticated: %d", code)
	}
	staffTok := "staff"
	principals[staffTok] = authctx.Principal{UserID: doc, FacilityID: facA, Role: "doctor"}
	if code, _, _, _ := do("/api/v1/me/records?family_member_id="+memA, staffTok); code != 403 {
		t.Errorf("staff on a patient endpoint: %d", code)
	}

	// --- history, vitals ---
	code, m, raw, _ = do("/api/v1/me/records/history?family_member_id="+memA+"&limit=1", "a")
	if code != 200 || len(m["data"].([]any)) != 1 || m["next_cursor"] == nil || strings.Contains(raw, vOther) {
		t.Fatalf("history 1: %d %s", code, raw)
	}
	first := m["data"].([]any)[0].(map[string]any)
	if first["date"] != "2026-11-20" || first["doctor_name"] != "dr. Anindya Prameswari, Sp.A" || first["facility_name"] != "Klinik Sehat Bersama" {
		t.Errorf("history item: %v", first)
	}
	if code, m, _, _ := do("/api/v1/me/records/history?family_member_id="+memA+"&limit=1&cursor="+m["next_cursor"].(string), "a"); code != 200 || len(m["data"].([]any)) != 1 || m["next_cursor"] != nil {
		t.Errorf("history 2: %d %v", code, m)
	}
	if code, _, _, _ := do("/api/v1/me/records/history?family_member_id="+memA+"&cursor=junk", "a"); code != 422 {
		t.Errorf("bad cursor: %d", code)
	}
	code, m, raw, _ = do("/api/v1/me/vitals?family_member_id="+memA+"&type=bp&type=weight", "a")
	pts := m["data"].([]any)
	if code != 200 || len(pts) != 4 || strings.Contains(raw, `"height"`) {
		t.Fatalf("vitals: %d %s", code, raw)
	}
	if p := pts[0].(map[string]any); p["type"] != "weight" && p["type"] != "bp" {
		t.Errorf("point: %v", p)
	}
	if code, m, _, _ := do("/api/v1/me/vitals?family_member_id="+memA+"&type=mood", "a"); code != 422 {
		t.Errorf("bad type: %d %v", code, m)
	}

	// --- lab results ---
	code, m, raw, _ = do("/api/v1/me/lab-results?family_member_id="+memA, "a")
	list := m["data"].([]any)
	if code != 200 || len(list) != 1 || list[0].(map[string]any)["id"] != labOK || list[0].(map[string]any)["is_new"] != true || list[0].(map[string]any)["abnormal_count"] != float64(1) {
		t.Fatalf("lab list: %d %s", code, raw)
	}
	for _, banned := range []string{labUnreviewed, labOther} {
		if strings.Contains(raw, banned) {
			t.Errorf("list leaks %q", banned)
		}
	}
	code, m, raw, h = do("/api/v1/me/lab-results/"+labOK, "a")
	if code != 200 || h["Cache-Control"][0] != "no-store" || m["is_new"] != true {
		t.Fatalf("lab detail: %d %s", code, raw)
	}
	items := m["items"].([]any)
	if items[0].(map[string]any)["flag"] != "low" || items[1].(map[string]any)["flag"] != "normal" { // 14 equals the limit: normal
		t.Errorf("flags: %v", items)
	}
	if m["doctor_note"] != "Perbanyak minum." || m["pdf_available"] != true {
		t.Errorf("detail: %s", raw)
	}
	if _, m, _, _ := do("/api/v1/me/lab-results/"+labOK, "a"); m["is_new"] != false {
		t.Errorf("second read must not be new: %v", m)
	}
	if _, m, _, _ := do("/api/v1/me/lab-results?family_member_id="+memA+"&status=new", "a"); len(m["data"].([]any)) != 0 {
		t.Errorf("nothing is new any more: %v", m)
	}
	if code, m, _, _ := do("/api/v1/me/lab-results/"+labUnreviewed, "a"); code != 409 || errCode(m) != "lab_result_not_released" {
		t.Errorf("unreviewed: %d %v", code, m)
	}
	if code, m, _, _ := do("/api/v1/me/lab-results/"+labOther, "a"); code != 404 || errCode(m) != "lab_result_not_found" {
		t.Errorf("another patient's result: %d %v", code, m)
	}
	if code, m, _, _ := do("/api/v1/me/lab-results/"+labOK, "b"); code != 404 || errCode(m) != "lab_result_not_found" {
		t.Errorf("another account's result: %d %v", code, m)
	}
	if code, _, _, _ := do("/api/v1/me/lab-results/not-a-uuid", "a"); code != 404 {
		t.Errorf("bad id: %d", code)
	}

	// --- pdf ---
	req := httptest.NewRequest("GET", "/api/v1/me/lab-results/"+labOK+"/pdf", nil)
	req.Header.Set("Authorization", "Bearer a")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "application/pdf" || !strings.HasPrefix(rec.Body.String(), "%PDF") || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("pdf: %d %s", rec.Code, rec.Header())
	}
	if code, m, _, _ := do("/api/v1/me/lab-results/"+labUnreviewed+"/pdf", "a"); code != 409 || errCode(m) != "lab_result_not_released" {
		t.Errorf("unreviewed pdf: %d %v", code, m)
	}
	if code, _, _, _ := do("/api/v1/me/lab-results/"+labOther+"/pdf", "a"); code != 404 {
		t.Errorf("another patient's pdf: %d", code)
	}

	// --- audit: every successful read of data is recorded, with the facility and patient, and no content ---
	got := strings.Join(actions(), ",")
	for _, want := range []string{"record.view", "vitals.view", "lab_result.list", "lab_result.view", "lab_result.export"} {
		if !strings.Contains(got, want) {
			t.Errorf("audit lacks %s: %s", want, got)
		}
	}
	var meta string
	if err := pool.QueryRow(ctx, `SELECT COALESCE(metadata::text, '') FROM audit_logs WHERE action = 'lab_result.view'`).Scan(&meta); err != nil || strings.Contains(meta, "Hemoglobin") {
		t.Errorf("audit metadata: %q %v", meta, err)
	}
	_ = facB
}
