package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	maternalhttp "github.com/sangmul/medikmu-backend/internal/maternal/http"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// TestMaternalEndToEnd wires the maternal module as main does: staff book a pregnancy and record visits, the mother sees them in
// the app in plain language, the pregnancy is closed, and the postnatal and newborn follow-up runs.
func TestMaternalEndToEnd(t *testing.T) {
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
	srv := httpx.NewRouter(config.Config{}, maternalhttp.New(stack.maternal, verify).Mount)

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
	staff("nurse", "Bidan Sari", "nurse", facA)
	staff("doc", "dr. Anindya", "doctor", facA)
	staff("desk", "Front desk", "staff", facA)
	staff("docB", "dr. Lain", "doctor", facB)
	account := func(token, sex string) (user, member string) {
		user = one(`INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', 'Pengguna') RETURNING id::text`, token+"@x.test")
		member = one(`INSERT INTO family_members (user_id, full_name, relation, sex, birth_date) VALUES ($1, 'Sari Wulandari', 'self', $2, '1995-03-02') RETURNING id::text`, user, sex)
		principals[token] = authctx.Principal{UserID: user}
		return user, member
	}
	userA, memA := account("a", "F")
	_, memB := account("b", "F")
	userM, memM := account("m", "M")
	newPatient := func(mrn, name string) string {
		return one(`INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, consent_at)
			VALUES ($1, $2, $3, 'F', '1995-03-02', '081234565566', 'private', now()) RETURNING id::text`, facA, mrn, name)
	}
	mother := newPatient("RM-000301", "Sari Wulandari")
	exec(`INSERT INTO patient_links (family_member_id, patient_id, facility_id, user_id, created_via, consent_at, consent_version)
		VALUES ($1, $2, $3, $4, 'claim', now(), 'link-v1')`, memA, mother, facA, userA)
	_ = userM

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
	wib := time.FixedZone("WIB", 7*3600)
	day := func(offset int) string { return time.Now().In(wib).AddDate(0, 0, offset).Format("2006-01-02") }
	lmp := day(-33 * 7) // 33 weeks pregnant today
	at := func(week int) string {
		d, _ := time.Parse("2006-01-02", lmp)
		return d.AddDate(0, 0, 7*week).Format("2006-01-02")
	}
	// Everything a patient is shown goes through here: no referral wording and no staff-only text may reach the mother.
	patientGet := func(path, token string) (int, map[string]any, string) {
		code, m, raw := do("GET", path, token, nil)
		low := strings.ToLower(raw)
		if strings.Contains(low, "refer") || strings.Contains(raw, "STAFFONLY") {
			t.Errorf("%s leaks clinical or staff-only wording: %s", path, raw)
		}
		return code, m, raw
	}

	// --- booking ---
	pb := "/api/v1/patients/" + mother + "/pregnancies"
	book := map[string]any{"lmp": lmp, "gravida": 2, "para": 1, "risks": []string{"Age over 35"}, "pre_pregnancy_weight_kg": 55.0, "height_cm": 158}
	if code, m, _ := do("POST", pb, "desk", book); code != 403 {
		t.Errorf("front desk books: %d %v", code, m)
	}
	if code, m, _ := do("POST", pb, "docB", book); code != 404 || errCode(m) != "patient_not_found" {
		t.Errorf("other facility books: %d %v", code, m)
	}
	for name, mut := range map[string]map[string]any{"future lmp": {"lmp": day(1)}, "old lmp": {"lmp": day(-46 * 7)}, "para = gravida": {"para": 2}, "risk": {"risks": []string{"Tall"}}} {
		b := map[string]any{}
		for k, v := range book {
			b[k] = v
		}
		for k, v := range mut {
			b[k] = v
		}
		if code, m, _ := do("POST", pb, "nurse", b); code != 422 || errCode(m) != "validation_failed" {
			t.Errorf("%s: %d %v", name, code, m)
		}
	}
	code, m, raw := do("POST", pb, "nurse", book)
	if code != 201 {
		t.Fatalf("book: %d %s", code, raw)
	}
	preg := m["id"].(string)
	if m["week"] != float64(33) || m["trimester"] != float64(3) || m["due_date"] == nil || m["status"] != "active" {
		t.Errorf("booked: %s", raw)
	}
	if code, m, _ := do("POST", pb, "doc", book); code != 409 || errCode(m) != "pregnancy_active_exists" {
		t.Errorf("second active: %d %v", code, m)
	}
	vp := "/api/v1/pregnancies/" + preg

	// --- antenatal visits ---
	if code, m, _ := do("POST", vp+"/postnatal-visits", "nurse", map[string]any{"date": day(0)}); code != 422 || errCode(m) != "not_delivered" {
		t.Errorf("postnatal on an active pregnancy: %d %v", code, m)
	}
	for name, v := range map[string]map[string]any{
		"one bp number":   {"date": at(8), "bp_sys": 110},
		"sys <= dia":      {"date": at(8), "bp_sys": 70, "bp_dia": 80},
		"weight":          {"date": at(8), "weight_kg": 20},
		"nothing":         {"date": at(8)},
		"future":          {"date": day(2), "weight_kg": 60},
		"unknown check":   {"date": at(8), "checks": []map[string]any{{"key": "mri", "status": "done"}}},
		"bad check state": {"date": at(8), "checks": []map[string]any{{"key": "usg_t1", "status": "maybe"}}},
	} {
		if code, m, _ := do("POST", vp+"/visits", "nurse", v); code != 422 || errCode(m) != "validation_failed" {
			t.Errorf("%s: %d %v", name, code, m)
		}
	}
	if code, m, _ := do("POST", vp+"/visits", "nurse", map[string]any{"date": day(-34 * 7), "weight_kg": 60}); code != 422 || errCode(m) != "date_before_lmp" {
		t.Errorf("before lmp: %d %v", code, m)
	}
	if code, _, _ := do("POST", vp+"/visits", "desk", map[string]any{"date": at(8), "weight_kg": 60}); code != 403 {
		t.Errorf("front desk visit: %d", code)
	}
	if code, _, _ := do("POST", vp+"/visits", "docB", map[string]any{"date": at(8), "weight_kg": 60}); code != 404 {
		t.Errorf("other facility visit: %d", code)
	}
	visits := []map[string]any{
		{"date": at(8), "weight_kg": 55.8, "bp_sys": 110, "bp_dia": 70, "hb": 12.0, "checks": []map[string]any{{"key": "blood_tests", "status": "done"}, {"key": "triple_elimination", "status": "done", "value": "Non-reactive"}}},
		{"date": at(11), "weight_kg": 56.3, "bp_sys": 108, "bp_dia": 68, "checks": []map[string]any{{"key": "usg_t1", "status": "done"}}},
		{"date": at(20), "weight_kg": 59.8, "bp_sys": 110, "bp_dia": 70, "fundal_cm": 20, "fhr": 140, "td": true},
		{"date": at(26), "weight_kg": 62.2, "bp_sys": 112, "bp_dia": 72, "lila_cm": 25.5, "fundal_cm": 27, "fhr": 142, "hb": 11.4, "shared_note": "Minum tablet zat besi setiap malam."},
	}
	for i, v := range visits {
		if code, _, raw := do("POST", vp+"/visits", "nurse", v); code != 201 {
			t.Fatalf("visit %d: %d %s", i+1, code, raw)
		}
	}
	// A mild first look: the mother sees normal findings and no alerts.
	code, m, raw = patientGet("/api/v1/kia/antenatal?family_member_id="+memA, "a")
	if code != 200 {
		t.Fatalf("antenatal: %d %s", code, raw)
	}
	pv := m["pregnancy"].(map[string]any)
	if pv["week"] != float64(33) || pv["trimester"] != float64(3) || pv["visits_done"] != float64(4) || pv["visits_total"] != float64(6) || len(pv["alerts"].([]any)) != 0 || pv["family_member_id"] != memA {
		t.Errorf("antenatal: %s", raw)
	}
	fill := pv["trimester_fill"].([]any)
	if fill[0] != 1.0 || fill[1] != 1.0 || fill[2] != 0.43 {
		t.Errorf("trimester fill: %v", fill)
	}
	steps := pv["steps"].([]any)
	if steps[3].(map[string]any)["state"] != "done" || steps[4].(map[string]any)["state"] != "current" || steps[5].(map[string]any)["state"] != "upcoming" {
		t.Errorf("steps: %v", steps)
	}
	body := pv["body"].(map[string]any)
	if body["before_kg"] != 55.0 || body["bmi"] != 22.0 || body["bmi_label"] != "normal" || body["latest_kg"] != 62.2 || body["gained_kg"] != 7.2 || len(body["weights"].([]any)) != 4 {
		t.Errorf("body: %v", body)
	}
	if g := body["recommended_gain_kg"].(map[string]any); g["min"] != 11.5 || g["max"] != 16.0 {
		t.Errorf("recommended gain: %v", g)
	}
	byKey := func(list any, key string) map[string]any {
		for _, x := range list.([]any) {
			if x.(map[string]any)["key"] == key {
				return x.(map[string]any)
			}
		}
		return nil
	}
	if c := byKey(pv["checks"], "triple_elimination"); c["badge"] != "Non-reactive" || c["tone"] != "green" {
		t.Errorf("triple elimination: %v", c)
	}
	if c := byKey(pv["checks"], "glucose"); c["tone"] != "amber" || c["badge"] != "Not recorded" { // weeks 24-28 passed
		t.Errorf("glucose: %v", c)
	}
	if c := byKey(pv["checks"], "td"); c["badge"] != "Done" {
		t.Errorf("td: %v", c)
	}
	last := pv["last_visit"].(map[string]any)
	if last["number"] != float64(4) || byKey(last["findings"], "bp")["value"] != "112/72 mmHg" || byKey(last["findings"], "lila")["badge"] != "Above 23.5" || byKey(last["findings"], "weight")["badge"] != "+7.2 kg" {
		t.Errorf("last visit: %v", last)
	}
	if nv := pv["next_visit"].(map[string]any); nv["number"] != float64(5) || nv["label"] != "Visit 5" {
		t.Errorf("next visit: %v", nv)
	}

	// The fifth visit is alarming and has a staff-only note: staff see clinical alerts, the mother a plain line and no note.
	code, m, raw = do("POST", vp+"/visits", "doc", map[string]any{"date": at(32), "weight_kg": 63, "bp_sys": 165, "bp_dia": 112, "hb": 6.5, "fhr": 100, "note": "STAFFONLY refer to hospital"})
	if code != 201 || len(m["alerts"].([]any)) != 3 || !strings.Contains(raw, "Refer now") {
		t.Fatalf("alarming visit: %d %s", code, raw)
	}
	code, m, raw = patientGet("/api/v1/kia/antenatal?family_member_id="+memA, "a")
	pv = m["pregnancy"].(map[string]any)
	alerts := pv["alerts"].([]any)
	if code != 200 || len(alerts) != 3 || alerts[0].(map[string]any)["level"] != "stop" || !strings.Contains(alerts[0].(map[string]any)["text"].(string), "contact your midwife") {
		t.Errorf("patient alerts: %d %s", code, raw)
	}
	if byKey(pv["last_visit"].(map[string]any)["findings"], "bp")["tone"] != "red" || pv["visits_done"] != float64(5) {
		t.Errorf("alarming findings: %s", raw)
	}
	code, m, raw = patientGet("/api/v1/kia/antenatal/visits?family_member_id="+memA, "a")
	vs := m["data"].([]any)
	if code != 200 || len(vs) != 5 || vs[0].(map[string]any)["number"] != float64(1) || vs[3].(map[string]any)["note_for_patient"] != "Minum tablet zat besi setiap malam." ||
		vs[4].(map[string]any)["note_for_patient"] != nil || vs[0].(map[string]any)["by"] != "Bidan Sari" || vs[0].(map[string]any)["facility_name"] != "Klinik Sehat Bersama" {
		t.Errorf("patient visits: %d %s", code, raw)
	}
	if code, m, _ := patientGet("/api/v1/kia/antenatal?family_member_id="+memB, "a"); code != 404 || errCode(m) != "family_member_not_found" {
		t.Errorf("someone else's member: %d %v", code, m)
	}
	if code, m, _ := patientGet("/api/v1/kia/antenatal?family_member_id="+memM, "m"); code != 422 || errCode(m) != "member_sex_not_female" {
		t.Errorf("male member: %d %v", code, m)
	}
	if code, _, _ := patientGet("/api/v1/kia/antenatal", "a"); code != 422 {
		t.Errorf("no member: %d", code)
	}
	if code, _, _ := do("GET", "/api/v1/kia/antenatal?family_member_id="+memA, "nurse", nil); code != 403 {
		t.Errorf("staff on kia: %d", code)
	}
	if code, m, raw := patientGet("/api/v1/kia/antenatal?family_member_id="+memB, "b"); code != 200 || m["pregnancy"] != nil {
		t.Errorf("no pregnancy should be null: %d %s", code, raw)
	}
	// staff detail has the clinical wording and the staff note.
	code, m, raw = do("GET", vp, "doc", nil)
	if code != 200 || len(m["visits"].([]any)) != 5 || !strings.Contains(raw, "STAFFONLY") || !strings.Contains(raw, "eclampsia") {
		t.Errorf("staff detail: %d %s", code, raw)
	}
	if code, _, _ := do("GET", vp, "docB", nil); code != 404 {
		t.Errorf("other facility detail: %d", code)
	}
	if code, m, _ := do("GET", pb, "doc", nil); code != 200 || len(m["data"].([]any)) != 1 {
		t.Errorf("staff list: %d %v", code, m)
	}

	// --- close ---
	birth := day(-4)
	out := vp + "/outcome"
	if code, m, _ := do("PUT", out, "nurse", map[string]any{"status": "ended", "date": birth, "kind": "Live birth, normal"}); code != 422 || errCode(m) != "validation_failed" {
		t.Errorf("status and kind disagree: %d %v", code, m)
	}
	if code, m, _ := do("PUT", out, "nurse", map[string]any{"status": "delivered", "date": day(-300), "kind": "Live birth, normal"}); code != 422 || errCode(m) != "date_before_lmp" {
		t.Errorf("outcome before lmp: %d %v", code, m)
	}
	if code, m, raw := do("PUT", out, "nurse", map[string]any{"status": "delivered", "date": birth, "kind": "Live birth, normal"}); code != 200 || m["status"] != "delivered" || m["outcome"].(map[string]any)["date"] != birth {
		t.Fatalf("close: %d %s", code, raw)
	}
	if code, m, _ := do("PUT", out, "nurse", map[string]any{"status": "delivered", "date": birth, "kind": "Live birth, normal"}); code != 409 || errCode(m) != "pregnancy_closed" {
		t.Errorf("close twice: %d %v", code, m)
	}
	if code, m, _ := do("POST", vp+"/visits", "nurse", map[string]any{"date": day(0), "weight_kg": 60}); code != 409 || errCode(m) != "pregnancy_closed" {
		t.Errorf("visit on a closed pregnancy: %d %v", code, m)
	}
	if code, m, _ := patientGet("/api/v1/kia/antenatal?family_member_id="+memA, "a"); code != 200 || m["pregnancy"] != nil {
		t.Errorf("a closed pregnancy is not the active one: %d %v", code, m)
	}

	// --- postnatal (KF) ---
	pn := vp + "/postnatal-visits"
	kf := map[string]any{"date": day(-3), "bp_sys": 118, "bp_dia": 76, "temp_c": 38.2, "lochia": "Normal", "fundus": "Firm", "feeding": "Breast milk only", "vitamin_a": true, "family_planning": "Implant"}
	noBP := map[string]any{"date": day(-3), "lochia": "Normal", "fundus": "Firm", "feeding": "Breast milk only"}
	if code, m, _ := do("POST", pn, "nurse", noBP); code != 422 || errCode(m) != "bp_required" {
		t.Errorf("no bp: %d %v", code, m)
	}
	if code, m, _ := do("POST", pn, "nurse", map[string]any{"date": day(-5), "bp_sys": 110, "bp_dia": 70, "lochia": "Normal", "fundus": "Firm", "feeding": "Breast milk only"}); code != 422 || errCode(m) != "validation_failed" {
		t.Errorf("before birth: %d %v", code, m)
	}
	code, m, raw = do("POST", pn, "nurse", kf)
	if code != 201 || m["window"] != "KF1" || len(m["alerts"].([]any)) != 1 {
		t.Fatalf("kf1: %d %s", code, raw)
	}
	if code, m, _ := do("POST", pn, "doc", kf); code != 409 || errCode(m) != "visit_exists_for_day" {
		t.Errorf("same day twice: %d %v", code, m)
	}
	code, m, raw = patientGet("/api/v1/kia/postnatal?family_member_id="+memA, "a")
	kfs := m["kf"].([]any)
	if code != 200 || m["day"] != float64(4) || m["birth_date"] != birth || len(kfs) != 4 {
		t.Fatalf("postnatal: %d %s", code, raw)
	}
	k1, k2, k3 := kfs[0].(map[string]any), kfs[1].(map[string]any), kfs[2].(map[string]any)
	if k1["state"] != "done" || k1["badge"] != "Done - day 1" || k1["visit_id"] == nil || k2["state"] != "due" || k2["badge"] != "Due now" || len(k2["items"].([]any)) == 0 || k3["state"] != "upcoming" {
		t.Errorf("kf windows: %s", raw)
	}
	if va := m["vitamin_a"].(map[string]any); va["given"] != float64(1) || va["badge"] != "1 of 2 given" || va["tone"] != "amber" {
		t.Errorf("vitamin a: %v", va)
	}
	if fp := m["family_planning"].(map[string]any); fp["method"] != "Implant" {
		t.Errorf("family planning: %v", fp)
	}

	// --- newborn (KN) and birth care ---
	kn := vp + "/neonatal-visits"
	danger := map[string]any{"date": day(-1), "weight_g": 3100, "temp_c": 36.9, "breaths_per_min": 62, "feeding": "Breast milk only", "cord": "Dry", "signs": []string{"Fast breathing"}, "counselled": true}
	code, m, raw = do("POST", kn, "nurse", danger)
	if code != 201 || m["window"] != "KN2" || len(m["alerts"].([]any)) != 1 {
		t.Fatalf("kn2: %d %s", code, raw)
	}
	if code, m, _ := do("POST", kn, "nurse", map[string]any{"date": day(0), "feeding": "Breast milk only", "cord": "Dry"}); code != 422 || errCode(m) != "validation_failed" {
		t.Errorf("no reading: %d %v", code, m)
	}
	bcPath := vp + "/birth-care"
	bc := map[string]any{"date": birth, "done": map[string]bool{"cord": true, "imd": true, "vitK1": true, "eye": true, "hepB0": true}, "hepb0_batch_no": "HB-2411", "birth_weight_g": 3100, "birth_length_cm": 49, "birth_head_cm": 34,
		"screenings": map[string]string{"thyroid": "done", "heart": "pending"}}
	if code, _, raw := do("PUT", bcPath, "nurse", bc); code != 200 {
		t.Fatalf("birth care: %d %s", code, raw)
	}
	if code, m, _ := do("PUT", bcPath, "nurse", map[string]any{"date": birth, "done": map[string]bool{"magic": true}}); code != 422 {
		t.Errorf("unknown care: %d %v", code, m)
	}
	code, m, raw = patientGet("/api/v1/kia/neonatal?family_member_id="+memA, "a")
	if code != 200 || m["day"] != float64(4) {
		t.Fatalf("neonatal: %d %s", code, raw)
	}
	baby := m["baby"].(map[string]any)
	if baby["weight_g"] != 3100.0 || baby["length_cm"] != 49.0 || baby["head_cm"] != 34.0 || baby["birth_date"] != birth {
		t.Errorf("baby: %v", baby)
	}
	if hb := byKey(m["birth_care"], "hepB0"); hb["done"] != true || hb["batch_no"] != "HB-2411" {
		t.Errorf("hepB0: %v", hb)
	}
	kns := m["kn"].([]any)
	if kns[0].(map[string]any)["state"] != "missed" || kns[1].(map[string]any)["state"] != "done" || kns[1].(map[string]any)["detail"] != "3,100 g, breast milk only, cord dry" || kns[2].(map[string]any)["state"] != "upcoming" {
		t.Errorf("kn windows: %s", raw)
	}
	if byKey(m["screenings"], "thyroid")["badge"] != "Done" || byKey(m["screenings"], "heart")["badge"] != "Pending" {
		t.Errorf("screenings: %v", m["screenings"])
	}

	// --- staff dashboard ---
	code, m, raw = do("GET", "/api/v1/kia/due", "nurse", nil)
	rows := m["data"].([]any)
	if code != 200 || len(rows) != 1 {
		t.Fatalf("due: %d %s", code, raw)
	}
	row := rows[0].(map[string]any)
	if row["patient_name"] != "Sari Wulandari" || row["day"] != float64(4) || fmt.Sprint(row["kf_due"]) != "[KF2]" || fmt.Sprint(row["kn_missed"]) != "[KN1]" || fmt.Sprint(row["kf_missed"]) != "[]" {
		t.Errorf("due row: %s", raw)
	}
	if code, _, _ := do("GET", "/api/v1/kia/due", "desk", nil); code != 403 {
		t.Errorf("front desk due: %d", code)
	}
	if code, m, _ := do("GET", "/api/v1/kia/due", "docB", nil); code != 200 || len(m["data"].([]any)) != 0 {
		t.Errorf("other facility due: %d %v", code, m)
	}

	// --- periods end, and a stillbirth has no newborn schedule ---
	old := newPatient("RM-000302", "Dewi Lestari")
	if code, _, raw := do("POST", "/api/v1/patients/"+old+"/pregnancies", "nurse", map[string]any{"lmp": day(-300), "gravida": 1, "para": 0}); code != 201 {
		t.Fatalf("book old: %d %s", code, raw)
	} else {
		var mm map[string]any
		_ = json.Unmarshal([]byte(raw), &mm)
		op := "/api/v1/pregnancies/" + mm["id"].(string)
		if code, _, raw := do("PUT", op+"/outcome", "nurse", map[string]any{"status": "delivered", "date": day(-50), "kind": "Live birth, normal"}); code != 200 {
			t.Fatalf("close old: %d %s", code, raw)
		}
		if code, m, _ := do("POST", op+"/postnatal-visits", "nurse", map[string]any{"date": day(0), "bp_sys": 110, "bp_dia": 70, "lochia": "Normal", "fundus": "Firm", "feeding": "Breast milk only"}); code != 422 || errCode(m) != "after_postnatal_period" {
			t.Errorf("after 42 days: %d %v", code, m)
		}
		if code, m, _ := do("POST", op+"/neonatal-visits", "nurse", map[string]any{"date": day(0), "weight_g": 4000, "feeding": "Breast milk only", "cord": "Dry"}); code != 422 || errCode(m) != "after_neonatal_period" {
			t.Errorf("after 28 days: %d %v", code, m)
		}
	}
	still := newPatient("RM-000303", "Rina Marlina")
	_, mm, _ := do("POST", "/api/v1/patients/"+still+"/pregnancies", "nurse", map[string]any{"lmp": day(-280), "gravida": 1, "para": 0})
	sp := "/api/v1/pregnancies/" + mm["id"].(string)
	if code, _, raw := do("PUT", sp+"/outcome", "nurse", map[string]any{"status": "delivered", "date": day(-2), "kind": "Stillbirth"}); code != 200 {
		t.Fatalf("close stillbirth: %d %s", code, raw)
	}
	if code, m, _ := do("POST", sp+"/neonatal-visits", "nurse", map[string]any{"date": day(-1), "weight_g": 2000, "feeding": "Breast milk only", "cord": "Dry"}); code != 422 || errCode(m) != "not_live_birth" {
		t.Errorf("newborn visit after stillbirth: %d %v", code, m)
	}
	if code, m, _ := do("PUT", sp+"/birth-care", "nurse", map[string]any{"date": day(-1), "done": map[string]bool{"cord": true}}); code != 422 || errCode(m) != "not_live_birth" {
		t.Errorf("birth care after stillbirth: %d %v", code, m)
	}

	// --- audit: every read and write, and no medical content in the payload ---
	for _, a := range []string{"pregnancy.create", "anc_visit.create", "pregnancy.close", "postnatal_visit.create", "neonatal_visit.create", "birth_care.save", "pregnancy.read", "kia.view"} {
		if one(`SELECT count(*)::text FROM audit_logs WHERE action = $1`, a) == "0" {
			t.Errorf("no audit row for %s", a)
		}
	}
	if n := one(`SELECT count(*)::text FROM audit_logs WHERE action = 'kia.view' AND facility_id = $1 AND patient_id = $2`, facA, mother); n == "0" {
		t.Error("the patient view is not audited against the facility record")
	}
	if n := one(`SELECT count(*)::text FROM audit_logs WHERE action = 'pregnancy.close' AND (metadata::text ILIKE '%Stillbirth%' OR metadata::text ILIKE '%Live birth%' OR metadata::text ILIKE '%Miscarriage%')`); n != "0" {
		t.Error("the outcome kind is in the audit payload")
	}
}
