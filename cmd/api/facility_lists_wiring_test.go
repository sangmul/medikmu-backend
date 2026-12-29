package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	immunizationhttp "github.com/sangmul/medikmu-backend/internal/immunization/http"
	maternalhttp "github.com/sangmul/medikmu-backend/internal/maternal/http"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// TestFacilityWideLists runs the facility-wide due list, pregnancy list and the two CSV registers against Postgres through the
// real services: facility isolation, filters, cursor paging, roles and audit rows.
func TestFacilityWideLists(t *testing.T) {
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
	srv := httpx.NewRouter(config.Config{}, immunizationhttp.New(stack.immunization, verify).Mount, maternalhttp.New(stack.maternal, verify).Mount)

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
	staff := func(token, role, fac string) string {
		id := one(`INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', $2) RETURNING id::text`, token+"@x.test", token)
		exec(`INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, $3)`, id, fac, role)
		principals[token] = authctx.Principal{UserID: id, FacilityID: fac, Role: role}
		return id
	}
	nurseID := staff("nurse", "nurse", facA)
	staff("doc", "doctor", facA)
	staff("desk", "staff", facA)
	staff("docB", "doctor", facB)
	principals["patient"] = authctx.Principal{UserID: one(`INSERT INTO users (email, password_hash, full_name) VALUES ('p@x.test', 'x', 'p') RETURNING id::text`)}

	wib := time.FixedZone("WIB", 7*3600)
	day := func(d int) string { return time.Now().In(wib).AddDate(0, 0, d).Format("2006-01-02") }
	month := func(m int) string { return time.Now().In(wib).AddDate(0, -m, 0).Format("2006-01-02") }
	newPatient := func(fac, mrn, name, sex, birth string) string {
		return one(`INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, consent_at)
			VALUES ($1, $2, $3, $4, $5::date, '081234565566', 'private', now()) RETURNING id::text`, fac, mrn, name, sex, birth)
	}
	consent := one(`SELECT gen_random_uuid()::text`)
	giveDose := func(fac, patient, code, on string) {
		exec(`INSERT INTO immunization_doses (facility_id, patient_id, code, given_on, batch_no, expiry, site, vaccinator, consent_id, created_by)
			VALUES ($1, $2, $3, $4::date, 'B1', '2030-01-01', 'Left thigh', 'Bidan Sari', $5, $6)`, fac, patient, code, on, consent, nurseID)
	}

	// Children of facility A: Ayu (5 months, nothing given), Bima (5 months, birth dose given), Citra (30 months: too old), a dose of facility B's child.
	ayu := newPatient(facA, "RM-1", "Ayu Lestari", "F", month(5))
	bima := newPatient(facA, "RM-2", "=Bima Satria", "M", month(5))
	newPatient(facA, "RM-3", "Citra Dewi", "F", month(30))
	giveDose(facA, bima, "hb0", month(5))
	other := newPatient(facB, "RM-1", "Anak Lain", "F", month(5))
	giveDose(facB, other, "hb0", month(5))
	_ = ayu

	do := func(token, path string) (int, map[string]any, *httptest.ResponseRecorder) {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		var m map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &m)
		return rec.Code, m, rec
	}
	errCode := func(m map[string]any) string {
		e, _ := m["error"].(map[string]any)
		c, _ := e["code"].(string)
		return c
	}
	auditCount := func(action string) int {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE action = $1`, action).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// --- immunization due list ---
	if code, m, _ := do("desk", "/api/v1/immunizations/due"); code != 403 || errCode(m) != "forbidden" {
		t.Errorf("front desk: %d %v", code, m)
	}
	if code, _, _ := do("patient", "/api/v1/immunizations/due"); code != 403 {
		t.Errorf("patient app caller: %d", code)
	}
	code, m, rec := do("nurse", "/api/v1/immunizations/due?limit=100")
	if code != 200 || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("due: %d %v", code, m)
	}
	rows, _ := m["data"].([]any)
	names := map[string]int{}
	for _, r := range rows {
		row := r.(map[string]any)
		names[row["patient_name"].(string)]++
		if row["patient_name"] == "Anak Lain" || row["patient_name"] == "Citra Dewi" {
			t.Errorf("row of another facility or too old: %v", row)
		}
		if row["code"] == "hb0" && row["patient_name"] == "=Bima Satria" {
			t.Errorf("given dose listed: %v", row)
		}
	}
	// Ayu: hb0 is overdue (due at birth, 5 months ago), bcg, polio1, dpt1, pcv1, rota1, polio2... are overdue or due; Bima lacks everything but hb0.
	if names["Ayu Lestari"] < 5 || names["=Bima Satria"] < 4 {
		t.Errorf("rows per child = %v", names)
	}
	if m["next_cursor"] != nil {
		t.Errorf("next_cursor = %v", m["next_cursor"])
	}
	// The order is by patient name, then schedule order; which name sorts first depends on the database collation,
	// so look the row up instead of assuming the first one.
	var first map[string]any
	for _, r := range rows {
		if row := r.(map[string]any); row["patient_name"] == "Ayu Lestari" && row["code"] == "hb0" {
			first = row
			break
		}
	}
	if first == nil || first["state"] != "overdue" || first["age_months"].(float64) != 5 || first["days_overdue"].(float64) < 100 {
		t.Errorf("Ayu hb0 row = %v", first)
	}
	_, mo, _ := do("doc", "/api/v1/immunizations/due?status=overdue&vaccine=hb0&limit=100")
	if d, _ := mo["data"].([]any); len(d) != 1 {
		t.Errorf("overdue hb0 rows = %v", mo)
	}
	// Paging one row at a time covers the same rows once.
	var paged []string
	cursor := ""
	for i := 0; i < 200; i++ {
		path := "/api/v1/immunizations/due?limit=3"
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		_, pm, _ := do("nurse", path)
		for _, r := range pm["data"].([]any) {
			row := r.(map[string]any)
			paged = append(paged, row["patient_id"].(string)+row["code"].(string))
		}
		c, _ := pm["next_cursor"].(string)
		if c == "" {
			break
		}
		cursor = c
	}
	if len(paged) != len(rows) {
		t.Errorf("paged %d rows, all at once %d", len(paged), len(rows))
	}
	for _, bad := range []string{"status=late", "vaccine=nope", "before=x", "cursor=%21%21", "limit=0"} {
		if code, m, _ := do("nurse", "/api/v1/immunizations/due?"+bad); code != 422 || errCode(m) != "validation_failed" {
			t.Errorf("%s: %d %v", bad, code, m)
		}
	}
	if auditCount("immunization.read") < 3 {
		t.Error("due list reads were not audited")
	}

	// --- immunization register ---
	from, to := month(6), day(0)
	regPath := "/api/v1/reports/immunization-register.csv?from=" + from + "&to=" + to
	if code, _, _ := do("nurse", regPath); code != 403 {
		t.Errorf("nurse exports the register: %d", code)
	}
	code, _, rec = do("doc", regPath)
	if code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/csv") || !strings.Contains(rec.Header().Get("Content-Disposition"), "immunization-register.csv") {
		t.Fatalf("register: %d %v", code, rec.Header())
	}
	body := rec.Body.String()
	lines := strings.Split(strings.TrimSpace(body), "\n")
	if len(lines) != 2 || !strings.Contains(lines[1], "RM-2,'=Bima Satria") || !strings.Contains(lines[1], "Hepatitis B,Birth dose") || strings.Contains(body, "Anak Lain") {
		t.Errorf("register = %q", body)
	}
	if code, m, _ := do("doc", "/api/v1/reports/immunization-register.csv?from=2026-02-01&to=2026-01-01"); code != 422 || errCode(m) != "validation_failed" {
		t.Errorf("reversed range: %d %v", code, m)
	}
	// KIPI export and coverage report: doctor and admin only, severity only (never the note), counts only.
	exec(`UPDATE immunization_doses SET reaction_severity = 'Moderate', reaction_note = 'bengkak di paha' WHERE patient_id = $1`, bima)
	kipiPath := "/api/v1/reports/kipi.csv?from=" + from + "&to=" + to
	if code, _, _ := do("nurse", kipiPath); code != 403 {
		t.Errorf("nurse exports KIPI: %d", code)
	}
	code, _, rec = do("doc", kipiPath)
	kipi := rec.Body.String()
	if code != 200 || !strings.Contains(rec.Header().Get("Content-Disposition"), "kipi.csv") || strings.Count(kipi, "\n") != 2 || !strings.Contains(kipi, ",Moderate") || strings.Contains(kipi, "bengkak") {
		t.Errorf("kipi: %d %q", code, kipi)
	}
	covPath := "/api/v1/reports/immunization-coverage?from=" + from + "&to=" + to
	if code, _, _ := do("nurse", covPath); code != 403 {
		t.Errorf("nurse reads coverage: %d", code)
	}
	code, cov, _ := do("doc", covPath)
	if rows, _ := cov["data"].([]any); code != 200 || len(rows) != 20 || cov["from"] != from || cov["to"] != to {
		t.Errorf("coverage: %d %v", code, cov)
	}
	code, _, rec = do("doc", "/api/v1/reports/immunization-coverage.csv?from="+from+"&to="+to)
	if code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/csv") || strings.Count(rec.Body.String(), "\n") != 21 {
		t.Errorf("coverage csv: %d %q", code, rec.Body.String())
	}
	if code, m, _ := do("doc", "/api/v1/reports/immunization-coverage?from=x&to=y"); code != 422 || errCode(m) != "validation_failed" {
		t.Errorf("coverage with a bad range: %d %v", code, m)
	}
	if auditCount("immunization.export.kipi") != 1 || auditCount("immunization.report.coverage") != 2 {
		t.Errorf("audit rows: kipi %d, coverage %d", auditCount("immunization.export.kipi"), auditCount("immunization.report.coverage"))
	}
	// Voided doses leave the register.
	exec(`UPDATE immunization_doses SET void_at = now(), void_by = $1, void_reason = 'entered by mistake' WHERE patient_id = $2`, nurseID, bima)
	if _, _, rec := do("doc", regPath); strings.Count(rec.Body.String(), "\n") != 1 {
		t.Errorf("voided dose still in the register: %q", rec.Body.String())
	}
	if auditCount("immunization.export.register") != 2 {
		t.Errorf("register exports audited %d times", auditCount("immunization.export.register"))
	}

	// --- pregnancies ---
	mom := func(fac, mrn, name string) string { return newPatient(fac, mrn, name, "F", "1995-03-02") }
	book := func(fac, patient string, weeks int) string {
		return one(`INSERT INTO pregnancies (facility_id, patient_id, lmp, gravida, para, risks, created_by) VALUES ($1, $2, $3::date, 2, 1, '{"Anaemia"}', $4) RETURNING id::text`,
			fac, patient, day(-7*weeks), nurseID)
	}
	visit := func(fac, preg, patient string, daysAgo, weeks int) {
		exec(`INSERT INTO anc_visits (facility_id, pregnancy_id, patient_id, visit_date, weeks, weight_kg, bp_sys, bp_dia, td, note, created_by)
			VALUES ($1, $2, $3, $4::date, $5, 60.5, 120, 80, true, 'STAFFONLY', $6)`, fac, preg, patient, day(-daysAgo), weeks, nurseID)
	}
	m1, m2, m3, m4 := mom(facA, "RM-11", "Ibu Fitri"), mom(facA, "RM-12", "Ibu Gita"), mom(facA, "RM-13", "Ibu Hana"), mom(facB, "RM-11", "Ibu Lain")
	p1, p2, p3, p4 := book(facA, m1, 36), book(facA, m2, 20), book(facA, m3, 8), book(facB, m4, 30)
	// Fitri: 3 visits, last 4 days ago: on track. Gita: 2 visits, last 60 days ago: overdue. Hana: booked now, none yet: on track.
	visit(facA, p1, m1, 80, 22)
	visit(facA, p1, m1, 40, 28)
	visit(facA, p1, m1, 4, 36)
	visit(facA, p2, m2, 120, 3)
	visit(facA, p2, m2, 60, 12)
	visit(facB, p4, m4, 70, 20)
	// A closed pregnancy and an archived patient stay off the list.
	closed := mom(facA, "RM-14", "Ibu Selesai")
	exec(`INSERT INTO pregnancies (facility_id, patient_id, lmp, gravida, para, status, outcome_date, outcome_kind, created_by) VALUES ($1, $2, $3::date, 2, 1, 'delivered', $4::date, 'Live birth, normal', $5)`,
		facA, closed, day(-300), day(-20), nurseID)
	gone := mom(facA, "RM-15", "Ibu Arsip")
	book(facA, gone, 15)
	exec(`UPDATE patients SET archived_at = now() WHERE id = $1`, gone)
	_ = p3

	if code, m, _ := do("desk", "/api/v1/pregnancies"); code != 403 {
		t.Errorf("front desk lists pregnancies: %d %v", code, m)
	}
	code, m, rec = do("nurse", "/api/v1/pregnancies")
	if code != 200 || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("pregnancies: %d %v", code, m)
	}
	prow := map[string]map[string]any{}
	var order []string
	for _, r := range m["data"].([]any) {
		row := r.(map[string]any)
		prow[row["patient_name"].(string)] = row
		order = append(order, row["patient_name"].(string))
	}
	if strings.Join(order, ",") != "Ibu Fitri,Ibu Gita,Ibu Hana" {
		t.Fatalf("pregnancies (nearest due date first, own facility, active, not archived) = %v", order)
	}
	f, g, h := prow["Ibu Fitri"], prow["Ibu Gita"], prow["Ibu Hana"]
	if f["week"].(float64) != 36 || f["trimester"].(float64) != 3 || f["anc_visits"].(float64) != 3 || f["last_anc_date"] != day(-4) || f["anc_overdue"] != false || f["due_date"] == nil {
		t.Errorf("Fitri = %v", f)
	}
	if g["anc_overdue"] != true || g["anc_visits"].(float64) != 2 || g["last_anc_date"] != day(-60) {
		t.Errorf("Gita = %v", g)
	}
	if h["anc_overdue"] != false || h["last_anc_date"] != nil || h["anc_visits"].(float64) != 0 {
		t.Errorf("Hana = %v", h)
	}
	_, m, _ = do("doc", "/api/v1/pregnancies?anc_overdue=true")
	if d := m["data"].([]any); len(d) != 1 || d[0].(map[string]any)["patient_name"] != "Ibu Gita" {
		t.Errorf("anc_overdue=true = %v", m)
	}
	_, m, _ = do("nurse", "/api/v1/pregnancies?limit=2")
	if d := m["data"].([]any); len(d) != 2 || m["next_cursor"] == nil {
		t.Errorf("limit 2 = %v", m)
	}
	_, m2p, _ := do("nurse", "/api/v1/pregnancies?limit=2&cursor="+url.QueryEscape(m["next_cursor"].(string)))
	if d := m2p["data"].([]any); len(d) != 1 || d[0].(map[string]any)["patient_name"] != "Ibu Hana" || m2p["next_cursor"] != nil {
		t.Errorf("page 2 = %v", m2p)
	}
	if code, m, _ := do("nurse", "/api/v1/pregnancies?anc_overdue=maybe"); code != 422 || errCode(m) != "validation_failed" {
		t.Errorf("bad filter: %d %v", code, m)
	}
	if code, _, _ := do("docB", "/api/v1/pregnancies"); code != 200 {
		t.Errorf("facility B: %d", code)
	}
	if auditCount("pregnancy.read") < 5 {
		t.Error("pregnancy list reads were not audited")
	}
	// The single-pregnancy route still works next to the list.
	if code, _, _ := do("nurse", "/api/v1/pregnancies/"+p1); code != 200 {
		t.Errorf("GET /pregnancies/{id}: %d", code)
	}

	// --- antenatal register ---
	aPath := "/api/v1/reports/antenatal-register.csv?from=" + day(-100) + "&to=" + day(0)
	if code, _, _ := do("nurse", aPath); code != 403 {
		t.Errorf("nurse exports the antenatal register: %d", code)
	}
	code, _, rec = do("doc", aPath)
	if code != 200 || !strings.Contains(rec.Header().Get("Content-Disposition"), "antenatal-register.csv") {
		t.Fatalf("antenatal register: %d %v", code, rec.Header())
	}
	body = rec.Body.String()
	lines = strings.Split(strings.TrimSpace(body), "\n")
	// In range: Fitri's 3 visits and Gita's 2 (the 120-day-old one is out); Ibu Lain is another facility.
	if len(lines) != 5 || strings.Contains(body, "Ibu Lain") || strings.Contains(body, "STAFFONLY") {
		t.Fatalf("antenatal register = %q", body)
	}
	if !strings.Contains(lines[2], "RM-12,Ibu Gita") || !strings.Contains(lines[2], ",2,12,60.5,120/80,") || !strings.Contains(lines[2], ",Yes,Anaemia") {
		t.Errorf("second row (Gita, her 2nd visit) = %q", lines[2])
	}
	if !strings.HasPrefix(lines[4], day(-4)+",RM-11,Ibu Fitri") || !strings.Contains(lines[4], ",3,36,") {
		t.Errorf("last row = %q", lines[4])
	}
	if auditCount("pregnancy.export.antenatal_register") != 1 {
		t.Error("antenatal register export was not audited once")
	}
}
