package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	growthhttp "github.com/sangmul/medikmu-backend/internal/growth/http"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// TestGrowthEndToEnd wires growth as main does: staff measure a child, the parent sees the same z-scores in the patient app.
func TestGrowthEndToEnd(t *testing.T) {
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
	srv := httpx.NewRouter(config.Config{}, growthhttp.New(stack.growth, verify).Mount)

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
	base := "/api/v1/patients/" + patient + "/growth/"
	day := func(offset int) string {
		return time.Now().In(time.FixedZone("WIB", 7*3600)).AddDate(0, 0, offset).Format("2006-01-02")
	}

	// --- staff create ---
	code, m, raw := do("POST", base+"measurements", "nurse", map[string]any{"date": "2026-11-28", "weight_kg": 11.8, "length_cm": 86.0, "head_cm": 47.2, "note": "Posyandu"})
	if code != 201 {
		t.Fatalf("create: %d %s", code, raw)
	}
	id1 := m["id"].(string)
	if m["age_days"] != float64(816) || m["by"] != "Ns. Rina" || m["age_label"] != "2 tahun 2 bulan" || len(m["results"].([]any)) != 5 {
		t.Errorf("created: %s", raw)
	}
	first := m["results"].([]any)[0].(map[string]any)
	if first["indicator"] != "wfa" || first["category"].(map[string]any)["code"] == nil || first["flagged"] != false {
		t.Errorf("first result: %v", first)
	}
	if code, m, _ := do("POST", base+"measurements", "doc", map[string]any{"date": "2026-11-28", "weight_kg": 12}); code != 409 || errCode(m) != "measurement_exists" {
		t.Errorf("second the same day: %d %v", code, m)
	}
	if code, _, _ := do("POST", base+"measurements", "nurse", map[string]any{"date": "2026-10-28", "weight_kg": 11.2, "length_cm": 84.5, "lying": true}); code != 201 {
		t.Errorf("earlier: %d", code)
	}
	// validation, unlikely values, missing birth date, roles, tenant
	for name, body := range map[string]map[string]any{
		"future":       {"date": day(3), "weight_kg": 11},
		"before birth": {"date": "2024-01-01", "weight_kg": 3},
		"too old":      {"date": "2030-01-01", "weight_kg": 11},
		"nothing":      {"date": "2026-11-01"},
		"weight":       {"date": "2026-11-01", "weight_kg": 31},
		"length":       {"date": "2026-11-01", "length_cm": 34},
		"head":         {"date": "2026-11-01", "head_cm": 61},
	} {
		if code, m, _ := do("POST", base+"measurements", "nurse", body); code != 422 || errCode(m) != "validation_failed" {
			t.Errorf("%s: %d %v", name, code, m)
		}
	}
	code, m, raw = do("POST", base+"measurements", "nurse", map[string]any{"date": "2026-09-01", "weight_kg": 24})
	if code != 422 || errCode(m) != "measurement_unlikely" {
		t.Fatalf("unlikely: %d %s", code, raw)
	}
	if code, _, _ := do("POST", base+"measurements", "nurse", map[string]any{"date": "2026-09-01", "weight_kg": 24, "confirmed": true}); code != 201 {
		t.Errorf("confirmed: %d", code)
	}
	if code, _, _ := do("POST", base+"measurements", "desk", map[string]any{"date": "2026-11-01", "weight_kg": 11}); code != 403 {
		t.Errorf("front desk: %d", code)
	}
	if code, m, _ := do("POST", base+"measurements", "docB", map[string]any{"date": "2026-11-01", "weight_kg": 11}); code != 404 || errCode(m) != "patient_not_found" {
		t.Errorf("other facility: %d %v", code, m)
	}
	if code, _, _ := do("GET", base+"measurements", "docB", nil); code != 404 {
		t.Errorf("other facility list: %d", code)
	}
	if code, m, _ := do("POST", "/api/v1/growth/measurements/"+id1+"/void", "docB", map[string]any{"reason": "mencoba"}); code != 404 || errCode(m) != "measurement_not_found" {
		t.Errorf("other facility void: %d %v", code, m)
	}

	// --- list, chart, void ---
	code, m, raw = do("GET", base+"measurements", "nurse", nil)
	list := m["data"].([]any)
	if code != 200 || len(list) != 3 || list[0].(map[string]any)["date"] != "2026-09-01" || list[2].(map[string]any)["date"] != "2026-11-28" {
		t.Fatalf("list: %d %s", code, raw)
	}
	if code, m, _ := do("POST", "/api/v1/growth/measurements/"+id1+"/void", "nurse", map[string]any{"reason": "salah anak"}); code != 403 {
		t.Errorf("nurse void: %d %v", code, m)
	}
	if code, m, _ := do("POST", "/api/v1/growth/measurements/"+id1+"/void", "doc", map[string]any{"reason": "x"}); code != 422 {
		t.Errorf("short reason: %d %v", code, m)
	}
	code, m, raw = do("POST", "/api/v1/growth/measurements/"+id1+"/void", "doc", map[string]any{"reason": "salah anak"})
	if code != 200 || m["voided"].(map[string]any)["by"] != "dr. Anindya" || m["voided"].(map[string]any)["reason"] != "salah anak" {
		t.Fatalf("void: %d %s", code, raw)
	}
	if code, m, _ := do("POST", "/api/v1/growth/measurements/"+id1+"/void", "doc", map[string]any{"reason": "salah anak"}); code != 409 || errCode(m) != "already_voided" {
		t.Errorf("void twice: %d %v", code, m)
	}
	if _, m, _ := do("GET", base+"measurements", "nurse", nil); len(m["data"].([]any)) != 2 {
		t.Errorf("voided rows must be hidden by default: %v", m)
	}
	if _, m, _ := do("GET", base+"measurements?include_voided=true", "nurse", nil); len(m["data"].([]any)) != 3 {
		t.Errorf("include_voided: %v", m)
	}
	var kept int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM growth_measurements WHERE id = $1 AND void_at IS NOT NULL`, id1).Scan(&kept)
	if kept != 1 {
		t.Error("a voided row must be kept")
	}
	if code, _, _ := do("POST", base+"measurements", "nurse", map[string]any{"date": "2026-11-28", "weight_kg": 11.8, "length_cm": 86.0, "head_cm": 47.2}); code != 201 {
		t.Errorf("re-entering the day after a void: %d", code)
	}
	code, m, raw = do("GET", base+"chart?indicator=wfa", "doc", nil)
	curves := m["curves"].(map[string]any)
	if code != 200 || m["x_axis"] != "age_days" || len(curves) != 5 || len(curves["0"].([]any)) < 60 || len(m["points"].([]any)) != 3 {
		t.Fatalf("chart: %d %.300s", code, raw)
	}
	if _, m, _ := do("GET", base+"chart?indicator=wfh", "doc", nil); m["x_axis"] != "height_cm" || len(m["points"].([]any)) != 2 {
		t.Errorf("wfh chart: %v", m["x_axis"])
	}
	if code, _, _ := do("GET", base+"chart?indicator=zzz", "doc", nil); code != 422 {
		t.Errorf("bad indicator: %d", code)
	}

	// --- patient app ---
	code, m, raw = do("GET", "/api/v1/kia/growth?family_member_id="+memA, "a", nil)
	if code != 200 || m["sex"] != "F" || m["measured_on"] != "2026-11-28" || m["next_weighing"] == nil {
		t.Fatalf("kia growth: %d %s", code, raw)
	}
	inds := m["indicators"].([]any)
	got := map[string]map[string]any{}
	for _, x := range inds {
		xm := x.(map[string]any)
		got[xm["indicator"].(string)] = xm
	}
	if got["wfa"] != nil && got["wfa"]["measured_on"] != "2026-11-28" {
		t.Errorf("indicator measured_on: %s", raw)
	}
	if len(inds) != 4 || got["wfa"] == nil || got["lfa"] == nil || got["wfh"] == nil || got["hcfa"] == nil || got["wfh"]["suffix"] != " at 86 cm" {
		t.Errorf("indicators: %s", raw)
	}
	// The patient app and the clinic agree on every z-score.
	_, staffList, _ := do("GET", base+"measurements", "nurse", nil)
	var staffWFA any
	for _, row := range staffList["data"].([]any) {
		if row.(map[string]any)["date"] == "2026-11-28" {
			staffWFA = row.(map[string]any)["results"].([]any)[0].(map[string]any)["z"]
		}
	}
	if got["wfa"]["z"] != staffWFA {
		t.Errorf("z differs: patient app %v, clinic %v", got["wfa"]["z"], staffWFA)
	}
	code, m, raw = do("GET", "/api/v1/kia/growth/measurements?family_member_id="+memA, "a", nil)
	rows := m["data"].([]any)
	if code != 200 || len(rows) != 3 || rows[0].(map[string]any)["facility_name"] != "Klinik Sehat Bersama" || strings.Contains(raw, "Ns. Rina") || strings.Contains(raw, "Posyandu") {
		t.Errorf("kia measurements: %d %.300s", code, raw)
	}
	if _, m, _ := do("GET", "/api/v1/kia/growth/measurements?family_member_id="+memA+"&from=2026-11-01", "a", nil); len(m["data"].([]any)) != 1 {
		t.Errorf("from filter: %v", m)
	}
	if code, m, _ := do("GET", "/api/v1/kia/growth/chart?family_member_id="+memA+"&indicator=lfa", "a", nil); code != 200 || len(m["points"].([]any)) != 2 { // the September weight has no length
		t.Errorf("kia chart: %d %v", code, m["points"])
	}
	if code, m, _ := do("GET", "/api/v1/kia/growth?family_member_id="+memB, "a", nil); code != 404 || errCode(m) != "family_member_not_found" {
		t.Errorf("another account's member: %d %v", code, m)
	}
	if code, _, _ := do("GET", "/api/v1/kia/growth?family_member_id="+memA, "nurse", nil); code != 403 {
		t.Errorf("staff on kia: %d", code)
	}
	if code, _, _ := do("GET", "/api/v1/kia/growth", "a", nil); code != 422 {
		t.Errorf("missing member: %d", code)
	}
	// An unlinked member has nothing; a member past 61 months is out of range.
	_, memC := account("c")
	if code, m, _ := do("GET", "/api/v1/kia/growth?family_member_id="+memC, "c", nil); code != 200 || len(m["indicators"].([]any)) != 0 || m["measured_on"] != nil {
		t.Errorf("unlinked: %d %v", code, m)
	}
	exec(`UPDATE family_members SET birth_date = '2015-01-01' WHERE id = $1`, memC)
	if _, m, _ := do("GET", "/api/v1/kia/growth?family_member_id="+memC, "c", nil); m["age_out_of_range"] != true {
		t.Errorf("out of range: %v", m)
	}

	// --- audit ---
	for _, a := range []string{"growth.create", "growth.void", "growth.read", "growth.view"} {
		var c int
		_ = pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE action = $1`, a).Scan(&c)
		if c == 0 {
			t.Errorf("no audit row for %s", a)
		}
	}
}
