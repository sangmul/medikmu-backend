package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	immunizationhttp "github.com/sangmul/medikmu-backend/internal/immunization/http"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// TestImmunizationEndToEnd wires immunization as main does: staff record doses, the parent sees the same schedule in the app.
func TestImmunizationEndToEnd(t *testing.T) {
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
	srv := httpx.NewRouter(config.Config{}, immunizationhttp.New(stack.immunization, verify).Mount)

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
	staff := func(token, name, role, fac string) {
		id := one(`INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', $2) RETURNING id::text`, token+"@x.test", name)
		exec(`INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, $3)`, id, fac, role)
		principals[token] = authctx.Principal{UserID: id, FacilityID: fac, Role: role}
	}
	staff("nurse", "Ns. Rina", "nurse", facA)
	staff("doc", "dr. Anindya", "doctor", facA)
	staff("desk", "Front desk", "staff", facA)
	staff("docB", "dr. Lain", "doctor", facB)
	account := func(token string) (user, member string) {
		user = one(`INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', 'Pengguna') RETURNING id::text`, token+"@x.test")
		member = one(`INSERT INTO family_members (user_id, full_name, relation, sex, birth_date) VALUES ($1, 'Salsabila Nur', 'child', 'F', '2024-09-03') RETURNING id::text`, user)
		principals[token] = authctx.Principal{UserID: user}
		return user, member
	}
	userA, memA := account("a")
	_, memB := account("b")
	patient := one(`INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, consent_at)
		VALUES ($1, 'RM-000231', 'Salsabila Nur', 'F', '2024-09-03', '081234565566', 'private', now()) RETURNING id::text`, facA)
	exec(`INSERT INTO patient_links (family_member_id, patient_id, facility_id, user_id, created_via, consent_at, consent_version)
		VALUES ($1, $2, $3, $4, 'claim', now(), 'link-v1')`, memA, patient, facA, userA)
	consent := one(`SELECT gen_random_uuid()::text`)

	do := func(method, path, token string, body any) (int, map[string]any, string) {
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
		return rec.Code, m, rec.Body.String()
	}
	errCode := func(m map[string]any) string {
		e, _ := m["error"].(map[string]any)
		c, _ := e["code"].(string)
		return c
	}
	dose := func(code, date string) map[string]any {
		return map[string]any{"code": code, "date": date, "batch_no": "B-" + code, "expiry": "2030-01-01", "site": "Left thigh", "vaccinator": "Bidan Sari", "consent_id": consent}
	}
	base := "/api/v1/patients/" + patient + "/immunizations"

	// --- schedule: any signed-in user, cacheable ---
	req := httptest.NewRequest("GET", "/api/v1/immunizations/schedule", nil)
	req.Header.Set("Authorization", "Bearer a")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	var sched map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &sched)
	if rec.Code != 200 || len(sched["data"].([]any)) != 20 || sched["version"] != "buku-kia-2024" || sched["overdue_after_months"] != float64(3) || rec.Header().Get("Cache-Control") != "public, max-age=3600" {
		t.Fatalf("schedule: %d %s %s", rec.Code, rec.Header().Get("Cache-Control"), rec.Body.String())
	}
	if code, _, _ := do("GET", "/api/v1/immunizations/schedule", "nobody", nil); code != 401 {
		t.Errorf("schedule without a session: %d", code)
	}

	// --- staff record ---
	code, m, raw := do("POST", base, "nurse", dose("hb0", "2024-09-03"))
	if code != 201 {
		t.Fatalf("record hb0: %d %s", code, raw)
	}
	hb0 := m["id"].(string)
	if m["state"] != "given" || m["consent_id"] != consent {
		t.Errorf("recorded: %s", raw)
	}
	if code, m, _ := do("POST", base, "doc", dose("hb0", "2024-09-04")); code != 409 || errCode(m) != "dose_already_given" {
		t.Errorf("same dose twice: %d %v", code, m)
	}
	if code, m, _ := do("POST", base, "nurse", dose("dpt2", "2024-12-10")); code != 409 || errCode(m) != "dose_blocked" {
		t.Errorf("dpt2 before dpt1: %d %v", code, m)
	}
	bad := dose("bcg", "2024-10-03")
	bad["expiry"] = "2024-10-02"
	if code, m, _ := do("POST", base, "nurse", bad); code != 422 || errCode(m) != "vial_expired" {
		t.Errorf("expired vial: %d %v", code, m)
	}
	if code, m, _ := do("POST", base, "nurse", dose("bcg", "2024-08-01")); code != 422 || errCode(m) != "date_before_birth" {
		t.Errorf("before birth: %d %v", code, m)
	}
	noConsent := dose("bcg", "2024-10-03")
	delete(noConsent, "consent_id")
	if code, m, _ := do("POST", base, "nurse", noConsent); code != 422 || errCode(m) != "consent_required" {
		t.Errorf("no consent: %d %v", code, m)
	}
	blank := dose("bcg", "2024-10-03")
	blank["batch_no"], blank["site"] = " ", "Forehead"
	if code, m, _ := do("POST", base, "nurse", blank); code != 422 || errCode(m) != "validation_failed" {
		t.Errorf("blank batch: %d %v", code, m)
	}
	if code, m, _ := do("POST", base, "desk", dose("bcg", "2024-10-03")); code != 403 {
		t.Errorf("front desk: %d %v", code, m)
	}
	if code, m, _ := do("POST", base, "docB", dose("bcg", "2024-10-03")); code != 404 || errCode(m) != "patient_not_found" {
		t.Errorf("other facility: %d %v", code, m)
	}
	custom := dose("custom", "2025-03-12")
	custom["custom"] = "Influenza 2025"
	if code, _, raw := do("POST", base, "nurse", custom); code != 201 {
		t.Fatalf("custom: %d %s", code, raw)
	}
	for _, c := range [][2]string{{"bcg", "2024-10-03"}, {"polio1", "2024-10-03"}, {"dpt1", "2024-11-05"}, {"mr1", "2025-06-10"}} {
		if code, _, raw := do("POST", base, "nurse", dose(c[0], c[1])); code != 201 {
			t.Fatalf("record %s: %d %s", c[0], code, raw)
		}
	}
	// A booster needs its earlier dose: dpt4 is blocked while dpt3 is missing.
	if code, m, _ := do("POST", base, "nurse", dose("dpt4", "2026-03-03")); code != 409 || errCode(m) != "dose_blocked" {
		t.Errorf("dpt4 without dpt3: %d %v", code, m)
	}

	// --- reaction and void ---
	if code, m, _ := do("POST", "/api/v1/immunizations/"+hb0+"/reaction", "nurse", map[string]any{"severity": "Mild", "note": "x"}); code != 422 || errCode(m) != "validation_failed" {
		t.Errorf("short note: %d %v", code, m)
	}
	if code, m, raw := do("POST", "/api/v1/immunizations/"+hb0+"/reaction", "nurse", map[string]any{"severity": "Mild", "note": "Demam 38 C selama 1 hari"}); code != 200 || m["reaction"].(map[string]any)["severity"] != "Mild" {
		t.Errorf("reaction: %d %s", code, raw)
	}
	if code, _, _ := do("POST", "/api/v1/immunizations/"+hb0+"/reaction", "docB", map[string]any{"severity": "Mild", "note": "Demam"}); code != 404 {
		t.Errorf("reaction from another facility: %d", code)
	}
	if code, m, _ := do("POST", "/api/v1/immunizations/"+hb0+"/void", "nurse", map[string]any{"reason": "x"}); code != 422 {
		t.Errorf("short reason: %d %v", code, m)
	}
	if code, m, _ := do("POST", "/api/v1/immunizations/"+hb0+"/void", "docB", map[string]any{"reason": "wrong child"}); code != 404 {
		t.Errorf("void from another facility: %d %v", code, m)
	}

	// --- staff list: schedule with the records ---
	code, m, raw = do("GET", base, "doc", nil)
	if code != 200 || len(m["doses"].([]any)) != 20 || m["summary"].(map[string]any)["doses_given"] != float64(5) || len(m["custom_doses"].([]any)) != 1 {
		t.Fatalf("staff list: %d %s", code, raw)
	}
	if code, _, _ := do("GET", base, "desk", nil); code != 403 {
		t.Errorf("front desk list: %d", code)
	}
	if code, _, _ := do("GET", base, "docB", nil); code != 404 {
		t.Errorf("other facility list: %d", code)
	}

	// --- patient app ---
	kia := "/api/v1/kia/immunizations?family_member_id=" + memA
	code, m, raw = do("GET", kia, "a", nil)
	if code != 200 {
		t.Fatalf("kia: %d %s", code, raw)
	}
	sum := m["summary"].(map[string]any)
	if sum["doses_given"] != float64(5) || sum["doses_total"] != float64(20) || m["birth_date"] != "2024-09-03" || len(m["custom_doses"].([]any)) != 1 {
		t.Errorf("kia summary: %s", raw)
	}
	for _, d := range m["doses"].([]any) {
		d := d.(map[string]any)
		if d["code"] == "mr1" {
			rec := d["record"].(map[string]any)
			if d["state"] != "given" || rec["facility_name"] != "Klinik Sehat Bersama" || rec["batch_no"] != "B-mr1" || rec["consent_id"] != nil {
				t.Errorf("mr1: %v", d)
			}
		}
		if d["code"] == "dpt4" && (d["state"] != "blocked" && d["state"] != "overdue" && d["state"] != "due") {
			t.Errorf("dpt4: %v", d)
		}
	}
	if code, m, _ := do("GET", "/api/v1/kia/immunizations?family_member_id="+memB, "a", nil); code != 404 || errCode(m) != "family_member_not_found" {
		t.Errorf("someone else's member: %d %v", code, m)
	}
	if code, _, _ := do("GET", "/api/v1/kia/immunizations", "a", nil); code != 422 {
		t.Errorf("no member: %d", code)
	}
	if code, _, _ := do("GET", kia, "nurse", nil); code != 403 {
		t.Errorf("staff on kia: %d", code)
	}
	// B has no links: nothing to show, nothing overdue.
	if code, m, raw := do("GET", "/api/v1/kia/immunizations?family_member_id="+memB, "b", nil); code != 200 || m["summary"].(map[string]any)["doses_given"] != float64(0) || m["summary"].(map[string]any)["overdue_count"] != float64(0) {
		t.Errorf("unlinked member: %d %s", code, raw)
	}

	// due: the same function as the screen; overdue first. Without a member only children up to 24 months count (she is 27).
	if _, m, _ := do("GET", "/api/v1/kia/immunizations/due", "a", nil); len(m["data"].([]any)) != 0 {
		t.Errorf("due without a member lists a child over 24 months: %v", m)
	}
	code, m, raw = do("GET", "/api/v1/kia/immunizations/due?family_member_id="+memA, "a", nil)
	if code != 200 {
		t.Fatalf("due: %d %s", code, raw)
	}
	var overdue, due int
	for _, d := range m["data"].([]any) {
		d := d.(map[string]any)
		if d["family_member_id"] != memA || d["member_name"] != "Salsabila Nur" {
			t.Errorf("due row: %v", d)
		}
		switch d["state"] {
		case "overdue":
			overdue++
		case "due":
			due++
		}
	}
	if overdue+due != int(sum["overdue_count"].(float64))+int(sum["due_count"].(float64)) {
		t.Errorf("due list (%d+%d) differs from the screen counts %v", overdue, due, sum)
	}

	// card: PDF of the non-voided doses only.
	req = httptest.NewRequest("GET", "/api/v1/kia/immunizations/card?family_member_id="+memA, nil)
	req.Header.Set("Authorization", "Bearer a")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.HasPrefix(rec.Body.String(), "%PDF") || rec.Header().Get("Content-Type") != "application/pdf" {
		t.Errorf("card: %d %s", rec.Code, rec.Header().Get("Content-Type"))
	}
	if code, _, _ := do("GET", "/api/v1/kia/immunizations/card?family_member_id="+memB, "a", nil); code != 404 {
		t.Errorf("card of someone else's member: %d", code)
	}
	if code, m, _ := do("GET", "/api/v1/kia/immunizations/card?family_member_id="+memB, "b", nil); code != 409 || errCode(m) != "pdf_not_ready" {
		t.Errorf("card without doses: %d %v", code, m)
	}

	// --- void keeps the row, frees the dose, hides it from the app ---
	if code, m, raw := do("POST", "/api/v1/immunizations/"+hb0+"/void", "doc", map[string]any{"reason": "entered for the wrong child"}); code != 200 || m["voided"].(map[string]any)["by"] != "dr. Anindya" {
		t.Fatalf("void: %d %s", code, raw)
	}
	if code, m, _ := do("POST", "/api/v1/immunizations/"+hb0+"/void", "doc", map[string]any{"reason": "again"}); code != 409 || errCode(m) != "already_voided" {
		t.Errorf("void twice: %d %v", code, m)
	}
	if code, m, _ := do("POST", "/api/v1/immunizations/"+hb0+"/reaction", "nurse", map[string]any{"severity": "Mild", "note": "Demam"}); code != 404 {
		t.Errorf("reaction on a voided dose: %d %v", code, m)
	}
	_, m, _ = do("GET", kia, "a", nil)
	if m["summary"].(map[string]any)["doses_given"] != float64(4) {
		t.Errorf("voided dose still counted: %v", m["summary"])
	}
	_, m, _ = do("GET", base+"?include_voided=true", "doc", nil)
	if v := m["voided"].([]any); len(v) != 1 || v[0].(map[string]any)["voided"].(map[string]any)["reason"] != "entered for the wrong child" {
		t.Errorf("voided list: %v", m["voided"])
	}
	if n := one(`SELECT count(*)::text FROM immunization_doses WHERE patient_id = $1`, patient); n != "6" {
		t.Errorf("rows after void: %s, want 6 (voiding never deletes)", n)
	}
	if code, _, raw := do("POST", base, "nurse", dose("hb0", "2024-09-03")); code != 201 {
		t.Errorf("re-record after void: %d %s", code, raw)
	}

	// --- audit ---
	for _, a := range []string{"immunization.create", "immunization.void", "immunization.reaction", "immunization.read", "immunization.view", "immunization.export"} {
		if one(`SELECT count(*)::text FROM audit_logs WHERE action = $1`, a) == "0" {
			t.Errorf("no audit row for %s", a)
		}
	}
	if n := one(`SELECT count(*)::text FROM audit_logs WHERE action = 'immunization.view' AND facility_id = $1 AND patient_id = $2`, facA, patient); n == "0" {
		t.Error("the patient view is not audited against the facility record")
	}
}
