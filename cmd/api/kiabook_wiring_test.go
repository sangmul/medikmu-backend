package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	growthhttp "github.com/sangmul/medikmu-backend/internal/growth/http"
	immunizationhttp "github.com/sangmul/medikmu-backend/internal/immunization/http"
	kiabookhttp "github.com/sangmul/medikmu-backend/internal/kiabook/http"
	maternalhttp "github.com/sangmul/medikmu-backend/internal/maternal/http"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/pdf"
)

// TestKiaBookEndToEnd wires the digital Buku KIA as main does: the mother fills in her birth plan, counts movements and answers
// milestones; the book PDF gathers the clinic's entries over her linked records only.
func TestKiaBookEndToEnd(t *testing.T) {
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
	srv := httpx.NewRouter(config.Config{}, kiabookhttp.New(stack.kia, verify).Mount, maternalhttp.New(stack.maternal, verify).Mount,
		immunizationhttp.New(stack.immunization, verify).Mount, growthhttp.New(stack.growth, verify).Mount)
	limited := httpx.NewRouter(config.Config{}, kiabookhttp.New(stack.kia, verify, kiabookhttp.WithTapLimiter(httpx.NewLimiter(60, 1))).Mount)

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
	staff("docB", "dr. Lain", "doctor", facB)
	wib := time.FixedZone("WIB", 7*3600)
	now := time.Now().In(wib)
	day := func(offset int) string { return now.AddDate(0, 0, offset).Format("2006-01-02") }
	userA := one(`INSERT INTO users (email, password_hash, full_name) VALUES ('a@x.test', 'x', 'Ibu') RETURNING id::text`)
	principals["a"] = authctx.Principal{UserID: userA}
	userB := one(`INSERT INTO users (email, password_hash, full_name) VALUES ('b@x.test', 'x', 'Lain') RETURNING id::text`)
	principals["b"] = authctx.Principal{UserID: userB}
	member := func(user, name, sex, birth, bpjs string) string {
		return one(`INSERT INTO family_members (user_id, full_name, relation, sex, birth_date, bpjs_number) VALUES ($1, $2, 'self', $3, $4, NULLIF($5, '')) RETURNING id::text`, user, name, sex, birth, bpjs)
	}
	birthChild := now.AddDate(0, -26, 0).Format("2006-01-02")
	mom := member(userA, "Sari Wulandari", "F", "1995-03-02", "0001234567890")
	kid := member(userA, "Salsabila Nur", "F", birthChild, "")
	infant := member(userA, "Bayi Kecil", "M", now.AddDate(0, -4, 0).Format("2006-01-02"), "")
	boy := member(userA, "Budi", "M", "1990-01-01", "")
	other := member(userB, "Orang Lain", "F", "1993-05-05", "")
	patient := func(fac, mrn, name, birth string) string {
		return one(`INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, consent_at)
			VALUES ($1, $2, $3, 'F', $4, '081234565566', 'private', now()) RETURNING id::text`, fac, mrn, name, birth)
	}
	link := func(mem, pat, fac, user string) {
		exec(`INSERT INTO patient_links (family_member_id, patient_id, facility_id, user_id, created_via, consent_at, consent_version)
			VALUES ($1, $2, $3, $4, 'claim', now(), 'link-v1')`, mem, pat, fac, user)
	}
	pMom := patient(facA, "RM-000401", "Sari Wulandari", "1995-03-02")
	pKid := patient(facA, "RM-000402", "Salsabila Nur", birthChild)
	pKidB := patient(facB, "RM-000403", "Salsabila Nur", birthChild) // another clinic's record, never linked
	link(mom, pMom, facA, userA)
	link(kid, pKid, facA, userA)
	consent := one(`SELECT gen_random_uuid()::text`)

	do := func(srv http.Handler, method, path, token string, body any, hdr ...string) (int, map[string]any, string) {
		raw := ""
		if body != nil {
			b, _ := json.Marshal(body)
			raw = string(b)
		}
		req := httptest.NewRequest(method, path, strings.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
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
	get := func(path, token string, hdr ...string) (int, map[string]any, string) {
		return do(srv, "GET", path, token, nil, hdr...)
	}

	// --- clinic data the book gathers ---
	lmp := day(-20 * 7)
	if code, _, raw := do(srv, "POST", "/api/v1/patients/"+pMom+"/pregnancies", "nurse", map[string]any{"lmp": lmp, "gravida": 1, "para": 0}); code != 201 {
		t.Fatalf("book: %d %s", code, raw)
	}
	_, m, _ := do(srv, "GET", "/api/v1/patients/"+pMom+"/pregnancies", "nurse", nil)
	preg := m["data"].([]any)[0].(map[string]any)["id"].(string)
	visitDay := day(-3)
	if code, _, raw := do(srv, "POST", "/api/v1/pregnancies/"+preg+"/visits", "nurse", map[string]any{"date": visitDay, "weight_kg": 60.5, "bp_sys": 110, "bp_dia": 70}); code != 201 {
		t.Fatalf("visit: %d %s", code, raw)
	}
	dose := func(token, pat, batch string) {
		body := map[string]any{"code": "hb0", "date": birthChild, "batch_no": batch, "expiry": "2030-01-01", "site": "Left thigh", "vaccinator": "Bidan Sari", "consent_id": consent}
		if code, _, raw := do(srv, "POST", "/api/v1/patients/"+pat+"/immunizations", token, body); code != 201 {
			t.Fatalf("dose: %d %s", code, raw)
		}
	}
	dose("nurse", pKid, "LINKEDBATCH")
	dose("docB", pKidB, "UNLINKEDBATCH")
	growthDay := day(-10)
	if code, _, raw := do(srv, "POST", "/api/v1/patients/"+pKid+"/growth/measurements", "nurse", map[string]any{"date": growthDay, "weight_kg": 12.0, "length_cm": 86.0}); code != 201 {
		t.Fatalf("growth: %d %s", code, raw)
	}
	if code, _, raw := do(srv, "POST", "/api/v1/patients/"+pKidB+"/growth/measurements", "docB", map[string]any{"date": day(-5), "weight_kg": 12.1, "length_cm": 86.0}); code != 201 {
		t.Fatalf("growth B: %d %s", code, raw)
	}

	// --- birth plan ---
	code, m, raw := get("/api/v1/kia/birth-plan?family_member_id="+mom, "a")
	if code != 200 || len(m["items"].([]any)) != 10 || m["done_count"] != float64(0) || m["updated_at"] != nil || m["birth_place_note"] == "" {
		t.Fatalf("plan: %d %s", code, raw)
	}
	due, _ := time.Parse("2006-01-02", lmp)
	due = due.AddDate(0, 0, 280)
	items := m["items"].([]any)
	if items[0].(map[string]any)["id"] != "due" || items[0].(map[string]any)["detail"] != due.Format("2 Jan 2006") || m["due_date"] != due.Format("2006-01-02") {
		t.Errorf("due item: %v", items[0])
	}
	if jkn := items[3].(map[string]any); jkn["id"] != "jkn" || jkn["detail"] != "BPJS Kesehatan card added" {
		t.Errorf("jkn item: %v", jkn)
	}
	put := func(item, member string, body map[string]any, token string) (int, map[string]any, string) {
		b := map[string]any{"family_member_id": member}
		for k, v := range body {
			b[k] = v
		}
		return do(srv, "PUT", "/api/v1/kia/birth-plan/items/"+item, token, b)
	}
	code, m, raw = put("donor", mom, map[string]any{"done": true}, "a")
	if code != 200 || m["done_count"] != float64(1) || m["updated_at"] == nil || m["items"].([]any)[6].(map[string]any)["done"] != true {
		t.Fatalf("tick: %d %s", code, raw)
	}
	if _, m, _ = put("donor", mom, map[string]any{"done": false}, "a"); m["done_count"] != float64(0) {
		t.Errorf("untick: %v", m["done_count"])
	}
	if code, m, _ := put("flowers", mom, map[string]any{"done": true}, "a"); code != 404 || errCode(m) != "item_not_found" {
		t.Errorf("unknown item: %d %v", code, m)
	}
	if code, m, _ := put("donor", mom, nil, "a"); code != 422 || errCode(m) != "validation_failed" {
		t.Errorf("no done: %d %v", code, m)
	}
	if code, m, _ := put("donor", other, map[string]any{"done": true}, "a"); code != 404 || errCode(m) != "family_member_not_found" {
		t.Errorf("someone else's member: %d %v", code, m)
	}
	if code, m, _ := get("/api/v1/kia/birth-plan?family_member_id="+boy, "a"); code != 422 || errCode(m) != "member_sex_not_female" {
		t.Errorf("male member: %d %v", code, m)
	}
	if code, _, _ := get("/api/v1/kia/birth-plan?family_member_id="+mom, "nurse"); code != 403 {
		t.Errorf("staff on the plan: %d", code)
	}
	if code, _, _ := get("/api/v1/kia/birth-plan", "a"); code != 422 {
		t.Errorf("no member: %d", code)
	}

	// --- movement counter ---
	code, m, raw = get("/api/v1/kia/movement-counts?family_member_id="+mom, "a")
	if code != 200 || m["count"] != float64(0) || m["goal"] != float64(10) || m["since"] != nil || m["date"] != now.Format("2006-01-02") {
		t.Fatalf("movements: %d %s", code, raw)
	}
	tap := func(member, token string) (int, map[string]any, string) {
		return do(srv, "POST", "/api/v1/kia/movement-counts", token, map[string]any{"family_member_id": member})
	}
	for i := 1; i <= 3; i++ {
		if code, m, raw := tap(mom, "a"); code != 200 || m["count"] != float64(i) || m["since"] == nil || m["completed_at"] != nil {
			t.Fatalf("tap %d: %d %s", i, code, raw)
		}
	}
	for i := 0; i < 12; i++ {
		tap(mom, "a")
	}
	code, m, raw = tap(mom, "a")
	if code != 200 || m["count"] != float64(10) || m["completed_at"] == nil || m["elapsed_minutes"] == nil {
		t.Errorf("capped: %d %s", code, raw)
	}
	if code, m, _ := tap(other, "a"); code != 404 {
		t.Errorf("tap on someone else's member: %d %v", code, m)
	}
	if code, m, _ := tap(boy, "a"); code != 422 || errCode(m) != "member_sex_not_female" {
		t.Errorf("tap for a man: %d %v", code, m)
	}
	if code, m, _ := tap(member(userB, "Tanpa Hamil", "F", "1993-05-05", ""), "b"); code != 409 || errCode(m) != "no_active_pregnancy" {
		t.Errorf("tap without a pregnancy: %d %v", code, m)
	}
	if code, m, _ := get("/api/v1/kia/movement-counts?family_member_id="+mom+"&date="+day(-1), "a"); code != 200 || m["count"] != float64(0) || m["date"] != day(-1) {
		t.Errorf("yesterday: %d %v", code, m)
	}
	if code, m, _ := get("/api/v1/kia/movement-counts?family_member_id="+mom+"&date="+day(2), "a"); code != 422 {
		t.Errorf("future date: %d %v", code, m)
	}
	// The day follows the member's zone: UTC-11 is a different calendar day from UTC+14 at least once in every 24 hours.
	west, _ := time.LoadLocation("Pacific/Pago_Pago")
	east, _ := time.LoadLocation("Pacific/Kiritimati")
	for _, z := range []struct {
		name string
		loc  *time.Location
	}{{"Pacific/Pago_Pago", west}, {"Pacific/Kiritimati", east}} {
		if _, m, _ := get("/api/v1/kia/movement-counts?family_member_id="+mom, "a", "X-Timezone", z.name); m["date"] != time.Now().In(z.loc).Format("2006-01-02") {
			t.Errorf("zone %s: date %v", z.name, m["date"])
		}
	}
	if _, m, _ := get("/api/v1/kia/movement-counts?family_member_id="+mom, "a", "X-Timezone", "Not/AZone"); m["date"] != now.Format("2006-01-02") {
		t.Errorf("bad zone falls back to Jakarta: %v", m["date"])
	}
	// One tap a second: the second tap of a burst is refused.
	if code, _, _ := do(limited, "POST", "/api/v1/kia/movement-counts", "a", map[string]any{"family_member_id": mom}); code != 200 {
		t.Errorf("first tap: %d", code)
	}
	if code, m, _ := do(limited, "POST", "/api/v1/kia/movement-counts", "a", map[string]any{"family_member_id": mom}); code != 429 || errCode(m) != "rate_limited" {
		t.Errorf("second tap: %d %v", code, m)
	}

	// --- milestones ---
	code, m, raw = get("/api/v1/kia/milestones?family_member_id="+kid, "a")
	if code != 200 || m["age_band"] != "24_months" || m["age_band_label"] != "2 years" || len(m["questions"].([]any)) != 9 || m["total"] != float64(9) || m["answered"] != float64(0) || m["content_available"] != true {
		t.Fatalf("milestones: %d %s", code, raw)
	}
	answer := func(member, q string, ans any, token string) (int, map[string]any, string) {
		b := map[string]any{"family_member_id": member, "question_id": q}
		if ans != "absent" {
			b["answer"] = ans
		}
		return do(srv, "PUT", "/api/v1/kia/milestones/answers", token, b)
	}
	if code, m, raw := answer(kid, "m24-09", false, "a"); code != 200 || m["answered"] != float64(1) || m["yes_count"] != float64(0) || m["questions"].([]any)[8].(map[string]any)["answer"] != false {
		t.Errorf("answer no: %d %s", code, raw)
	}
	if _, m, _ := answer(kid, "m24-01", true, "a"); m["yes_count"] != float64(1) || m["answered"] != float64(2) {
		t.Errorf("answer yes: %v", m)
	}
	if _, m, _ := answer(kid, "m24-09", nil, "a"); m["answered"] != float64(1) || m["questions"].([]any)[8].(map[string]any)["answer"] != nil {
		t.Errorf("clear: %v", m)
	}
	if code, m, _ := answer(kid, "m24-99", true, "a"); code != 404 || errCode(m) != "question_not_found" {
		t.Errorf("unknown question: %d %v", code, m)
	}
	if code, m, _ := answer(kid, "m24-01", "absent", "a"); code != 422 || errCode(m) != "validation_failed" {
		t.Errorf("no answer field: %d %v", code, m)
	}
	if code, m, _ := answer(kid, "m24-01", "yes", "a"); code != 422 {
		t.Errorf("non-boolean answer: %d %v", code, m)
	}
	if code, m, _ := answer(other, "m24-01", true, "a"); code != 404 || errCode(m) != "family_member_not_found" {
		t.Errorf("someone else's member: %d %v", code, m)
	}
	if code, m, _ := answer(infant, "m24-01", true, "a"); code != 404 || errCode(m) != "question_not_found" {
		t.Errorf("a 24-month question for a 4-month-old: %d %v", code, m)
	}
	if _, m, _ := get("/api/v1/kia/milestones?family_member_id="+infant, "a"); m["age_band"] != "3_months" || m["content_available"] != false || len(m["questions"].([]any)) != 0 {
		t.Errorf("infant: %v", m)
	}
	if _, m, _ := get("/api/v1/kia/milestones?family_member_id="+mom, "a"); m["age_band"] != nil || len(m["questions"].([]any)) != 0 {
		t.Errorf("adult: %v", m)
	}

	// --- share ---
	code, m, raw = get("/api/v1/kia/share?family_member_id="+kid, "a")
	grants := m["grants"].([]any)
	if code != 200 || len(grants) != 1 || grants[0].(map[string]any)["locked"] != true || grants[0].(map[string]any)["grantee"].(map[string]any)["name"] != "Klinik Sehat Bersama" {
		t.Fatalf("share: %d %s", code, raw)
	}
	if lu := m["last_updated"].(map[string]any); lu["date"] != growthDay || lu["by"] != "Klinik Sehat Bersama" {
		t.Errorf("last updated of the child: %v", lu)
	}
	if _, m, _ = get("/api/v1/kia/share?family_member_id="+mom, "a"); m["last_updated"].(map[string]any)["date"] != visitDay {
		t.Errorf("last updated of the mother: %v", m["last_updated"])
	}
	if _, m, _ = get("/api/v1/kia/share?family_member_id="+infant, "a"); m["last_updated"] != nil || len(m["grants"].([]any)) != 0 {
		t.Errorf("nothing shared yet: %v", m)
	}
	if code, _, _ := get("/api/v1/kia/share?family_member_id="+other, "a"); code != 404 {
		t.Errorf("share of someone else's member: %d", code)
	}

	// --- the book as a PDF ---
	fetch := func(q, token string) (int, string, string) {
		req := httptest.NewRequest("GET", "/api/v1/kia/book/pdf?"+q, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		text := ""
		if rec.Code == 200 {
			var err error
			if text, err = pdf.ExtractText(rec.Body.Bytes()); err != nil {
				t.Fatalf("read pdf: %v", err)
			}
		}
		return rec.Code, rec.Header().Get("Content-Type"), text
	}
	code, ct, text := fetch("family_member_id="+kid, "a")
	if code != 200 || ct != "application/pdf" {
		t.Fatalf("child book: %d %s", code, ct)
	}
	for _, want := range []string{"Salsabila Nur", "Vaccines", "LINKEDBATCH", "Growth", "Development milestones", "Hepatitis B"} {
		if !strings.Contains(text, want) {
			t.Errorf("child book lacks %q", want)
		}
	}
	if strings.Contains(text, "UNLINKEDBATCH") || strings.Contains(text, day(-5)) {
		t.Error("the book holds data from a record that is not linked")
	}
	if strings.Contains(text, "Antenatal") {
		t.Error("a child's book has the mother's part")
	}
	code, _, text = fetch("family_member_id="+mom, "a")
	if code != 200 || !strings.Contains(text, "Antenatal visits") || !strings.Contains(text, visitDay) || !strings.Contains(text, "Pregnancy") {
		t.Errorf("mother's book: %d %q", code, text)
	}
	if code, _, _ := fetch("family_member_id="+kid+"&parts=mother", "a"); code != 422 {
		t.Errorf("mother part of a child: %d", code)
	}
	if code, _, _ := fetch("family_member_id="+mom+"&parts=pets", "a"); code != 422 {
		t.Errorf("unknown part: %d", code)
	}
	if code, _, _ := fetch("family_member_id="+other, "a"); code != 404 {
		t.Errorf("someone else's book: %d", code)
	}
	if req := httptest.NewRequest("GET", "/api/v1/kia/book/pdf?family_member_id="+other, nil); req != nil {
		req.Header.Set("Authorization", "Bearer b")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != 409 {
			t.Errorf("a book with nothing in it: %d %s", rec.Code, rec.Body.String())
		}
	}
	if code, _, _ := fetch("family_member_id="+mom, "nurse"); code != 403 {
		t.Errorf("staff on the book: %d", code)
	}
	if one(`SELECT count(*)::text FROM audit_logs WHERE action = 'kia.export' AND facility_id = $1 AND patient_id = $2`, facA, pKid) == "0" {
		t.Error("the export is not audited")
	}
	if one(`SELECT count(*)::text FROM audit_logs WHERE action = 'kia.export' AND facility_id = $1`, facB) != "0" {
		t.Error("an export is audited against a facility that was not linked")
	}
}
