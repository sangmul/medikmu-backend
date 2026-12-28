package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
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
	"github.com/sangmul/medikmu-backend/internal/platform/csvsafe"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/idempotency"
)

func TestBillingTariffsAndRecap(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	au := audit.NewPostgres(pool)
	stack := newClinicalStack(pool, au, nil)
	doctorsSvc := doctorsservice.New(doctorsstore.New(pool), au)
	facSvc := facilitiesservice.New(facilitiesstore.New(pool), au)
	st := billingstore.New(pool)
	svc := billingservice.New(st, billingVisits{stack.appointments}, billingPatients{stack.patients}, billingFees{doctorsSvc}, au,
		billingservice.WithFacility(billingFacility{facSvc}), billingservice.WithTariffs(st))
	tariffs := billingservice.NewTariffs(st, billingDoctors{doctorsSvc}, billingLabs{stack.labs}, au)
	principals := map[string]authctx.Principal{}
	verify := func(token string) (authctx.Principal, error) {
		if p, ok := principals[token]; ok {
			return p, nil
		}
		return authctx.Principal{}, fmt.Errorf("unknown token")
	}
	srv := httpx.NewRouter(config.Config{}, billinghttp.New(svc, verify, billinghttp.WithIdempotency(idempotency.NewPostgres(pool)), billinghttp.WithTariffs(tariffs)).Mount)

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
	fac := one(`INSERT INTO facilities (name, kind, address, city, timezone, phone) VALUES ('Klinik Sehat', 'clinic', 'Jl. A', 'Jakarta', 'Asia/Jakarta', '+62217000001') RETURNING id::text`)
	fac2 := one(`INSERT INTO facilities (name, kind, address, city, timezone, phone) VALUES ('Klinik Lain', 'clinic', 'Jl. B', 'Jakarta', 'Asia/Jakarta', '+62217000002') RETURNING id::text`)
	n := 0
	person := func(token, name, f, role string) string {
		n++
		id := one(`INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', $2) RETURNING id::text`, fmt.Sprintf("t%d@x.test", n), name)
		exec(`INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, $3)`, id, f, role)
		principals[token] = authctx.Principal{UserID: id, FacilityID: f, Role: role}
		return id
	}
	person("admin", "Admin", fac, "admin")
	person("staff", "Staf", fac, "staff")
	person("finance", "Keuangan", fac, "finance")
	person("nurse", "Perawat", fac, "nurse")
	person("other-admin", "Admin Lain", fac2, "admin")
	docA := person("docA", "dr. Anindya", fac, "doctor")
	docB := person("docB", "dr. Budi", fac, "doctor")
	docIdle := person("docIdle", "dr. Citra", fac, "doctor")
	docOther := person("docOther", "dr. Lain", fac2, "doctor")
	for _, d := range []struct{ id, f string }{{docA, fac}, {docB, fac}, {docIdle, fac}, {docOther, fac2}} {
		exec(`INSERT INTO doctor_profiles (facility_id, user_id, specialty, fee_in_person_idr, bookable) VALUES ($1, $2, 'general_practice', 120000, true)`, d.f, d.id)
	}

	do := func(method, path, token string, body any) (int, map[string]any, string) {
		rd := bytes.NewReader(nil)
		if body != nil {
			raw, _ := json.Marshal(body)
			rd = bytes.NewReader(raw)
		}
		req := httptest.NewRequest(method, path, rd)
		req.Header.Set("Authorization", "Bearer "+token)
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

	// Doctor fees: default list, who reads, who writes, validation, replacement.
	code, m, _ := do("GET", "/api/v1/doctors/me/consultation-fees", "docA", nil)
	if code != 200 || m["is_default"] != true || len(m["fees"].([]any)) != 4 {
		t.Fatalf("default fees: %d %v", code, m)
	}
	for _, tok := range []string{"admin", "finance", "staff", "docA"} {
		if code, _, _ := do("GET", "/api/v1/doctors/"+docA+"/consultation-fees", tok, nil); code != 200 {
			t.Errorf("%s reads the fees: %d", tok, code)
		}
	}
	for _, c := range []struct{ tok, path string }{{"nurse", "/doctors/" + docA}, {"docB", "/doctors/" + docA}} {
		if code, _, _ := do("GET", "/api/v1"+c.path+"/consultation-fees", c.tok, nil); code != 403 {
			t.Errorf("%s reads another doctor's fees: %d", c.tok, code)
		}
	}
	if code, m, _ := do("GET", "/api/v1/doctors/"+docOther+"/consultation-fees", "admin", nil); code != 404 || errCode(m) != "user_not_found" {
		t.Errorf("another facility's doctor: %d %v", code, m)
	}
	good := []map[string]any{{"code": "consultation", "name": "In-person consultation", "length_minutes": 30, "amount": 175000}, {"code": "follow_up", "name": "Follow-up", "length_minutes": 15, "amount": 80000}}
	for _, tok := range []string{"admin", "finance", "docB", "nurse"} {
		if code, _, _ := do("PUT", "/api/v1/doctors/"+docA+"/consultation-fees", tok, map[string]any{"fees": good}); code != 403 {
			t.Errorf("%s edits the fees: %d", tok, code)
		}
	}
	for name, fees := range map[string][]map[string]any{
		"empty":           {},
		"too low":         {{"code": "consultation", "name": "Konsultasi", "length_minutes": 30, "amount": 9999}},
		"too high":        {{"code": "consultation", "name": "Konsultasi", "length_minutes": 30, "amount": 100000001}},
		"fractional":      {{"code": "consultation", "name": "Konsultasi", "length_minutes": 30, "amount": 15000.5}},
		"no consultation": {{"code": "follow_up", "name": "Kontrol", "length_minutes": 15, "amount": 50000}},
		"bad code":        {{"code": "spa", "name": "Spa", "length_minutes": 30, "amount": 50000}},
		"short name":      {{"code": "consultation", "name": "K", "length_minutes": 30, "amount": 50000}},
		"length":          {{"code": "consultation", "name": "Konsultasi", "length_minutes": 4, "amount": 50000}},
	} {
		if code, m, _ := do("PUT", "/api/v1/doctors/me/consultation-fees", "docA", map[string]any{"fees": fees}); code != 422 {
			t.Errorf("fees %s: %d %v", name, code, m)
		}
	}
	_, bad, _ := do("PUT", "/api/v1/doctors/me/consultation-fees", "docA", map[string]any{"fees": []map[string]any{good[0], {"code": "follow_up", "name": "Kontrol", "length_minutes": 15, "amount": 5}}})
	if d := bad["error"].(map[string]any)["details"].(map[string]any); d["fees[1].amount"] == nil {
		t.Errorf("details keyed by row: %v", bad)
	}
	if code, m, _ := do("PUT", "/api/v1/doctors/me/consultation-fees", "docA", map[string]any{"fees": good}); code != 200 || m["is_default"] != false || len(m["fees"].([]any)) != 2 {
		t.Fatalf("save fees: %d %v", code, m)
	}
	if code, m, _ := do("PUT", "/api/v1/doctors/"+docA+"/consultation-fees", "docA", map[string]any{"fees": good[:1]}); code != 200 || len(m["fees"].([]any)) != 1 {
		t.Errorf("full replacement: %d %v", code, m)
	}
	code, all, _ := do("GET", "/api/v1/consultation-fees", "finance", nil)
	if rows := all["data"].([]any); code != 200 || len(rows) != 3 {
		t.Errorf("all doctors' fees (own facility only): %d %v", code, all)
	}
	if code, _, _ := do("GET", "/api/v1/consultation-fees", "staff", nil); code != 403 {
		t.Errorf("staff lists all fees: %d", code)
	}
	if code, m, _ := do("GET", "/api/v1/doctors/"+docA+"/consultation-fees", "other-admin", nil); code != 404 {
		t.Errorf("another facility reads: %d %v", code, m)
	}

	// A saved consultation fee is what the next bill charges.
	pat := one(`INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, consent_at)
		VALUES ($1, 'RM-1', 'Rendra', 'M', '2020-06-01', '081200000001', 'private', now()) RETURNING id::text`, fac)
	slot := 0
	visit := func(doctor string) string {
		slot++
		return one(`INSERT INTO appointments (facility_id, doctor_user_id, patient_id, starts_at, minutes, status, kind, source)
			VALUES ($1, $2, $3, date_trunc('day', now()) + ($4 || ' minutes')::interval, 15, 'done', 'inperson', 'staff') RETURNING id::text`, fac, doctor, pat, fmt.Sprint(slot*20))
	}
	if code, b, _ := do("POST", "/api/v1/bills", "staff", map[string]any{"visit_id": visit(docA)}); code != 201 || b["totals"].(map[string]any)["total"] != float64(175000) {
		t.Errorf("the bill takes the saved fee: %d %v", code, b)
	}
	if code, b, _ := do("POST", "/api/v1/bills", "staff", map[string]any{"visit_id": visit(docB)}); code != 201 || b["totals"].(map[string]any)["total"] != float64(120000) {
		t.Errorf("no saved list: the profile fee: %d %v", code, b)
	}

	// Tariffs.
	code, tr, _ := do("GET", "/api/v1/tariffs", "docA", nil)
	labs, _ := tr["lab_prices"].([]any)
	if code != 200 || len(labs) == 0 {
		t.Fatalf("tariffs: %d %v", code, tr)
	}
	first := labs[0].(map[string]any)
	if first["amount"] != first["standard_amount"] || tr["document_fees"].(map[string]any)["sick_leave"] != float64(0) {
		t.Errorf("without a clinic price the standard one shows: %v", first)
	}
	if code, _, _ := do("GET", "/api/v1/tariffs", "nurse", nil); code != 403 {
		t.Errorf("nurse reads tariffs: %d", code)
	}
	codeA := first["test_code"].(string)
	put := func(tok string, body map[string]any) (int, map[string]any) {
		c, m, _ := do("PUT", "/api/v1/tariffs", tok, body)
		return c, m
	}
	for _, tok := range []string{"staff", "finance", "docA"} {
		if c, _ := put(tok, map[string]any{"lab_prices": []any{}, "document_fees": map[string]any{"sick_leave": 1}}); c != 403 {
			t.Errorf("%s edits tariffs: %d", tok, c)
		}
	}
	for name, body := range map[string]map[string]any{
		"lab too low":  {"lab_prices": []any{map[string]any{"test_code": codeA, "amount": 999}}},
		"doc negative": {"document_fees": map[string]any{"sick_leave": -1}},
		"doc too high": {"document_fees": map[string]any{"sick_leave": 10000001}},
		"doc kind":     {"document_fees": map[string]any{"prescription": 1000}},
		"fractional":   {"lab_prices": []any{map[string]any{"test_code": codeA, "amount": 1500.5}}},
		"listed twice": {"lab_prices": []any{map[string]any{"test_code": codeA, "amount": 2000}, map[string]any{"test_code": codeA, "amount": 3000}}},
	} {
		if c, m := put("admin", body); c != 422 {
			t.Errorf("tariffs %s: %d %v", name, c, m)
		}
	}
	if c, m := put("admin", map[string]any{"lab_prices": []any{map[string]any{"test_code": "NOPE", "amount": 5000}}}); c != 422 || errCode(m) != "unknown_test" {
		t.Errorf("unknown test: %d %v", c, m)
	}
	if c, m := put("admin", map[string]any{"lab_prices": []any{map[string]any{"test_code": codeA, "amount": 5000}}, "document_fees": map[string]any{"sick_leave": 25000, "referral": 0}}); c != 200 {
		t.Fatalf("save tariffs: %d %v", c, m)
	}
	_, tr, _ = do("GET", "/api/v1/tariffs", "finance", nil)
	if got := tr["lab_prices"].([]any)[0].(map[string]any); got["amount"] != float64(5000) || got["standard_amount"] == float64(5000) {
		t.Errorf("clinic price over standard: %v", got)
	}
	if tr["document_fees"].(map[string]any)["sick_leave"] != float64(25000) || tr["updated_at"] == nil {
		t.Errorf("document fees: %v", tr)
	}
	if _, o, _ := do("GET", "/api/v1/tariffs", "other-admin", nil); o["document_fees"].(map[string]any)["sick_leave"] != float64(0) || o["lab_prices"].([]any)[0].(map[string]any)["amount"] == float64(5000) {
		t.Errorf("another facility's tariffs leak: %v", o["document_fees"])
	}
	if price, _, err := tariffs.LabPrice(ctx, fac, codeA); err != nil || price != 5000 {
		t.Errorf("LabPrice: %d %v", price, err)
	}

	// Recap. Paid bills count on the Jakarta day of paid_at; open bills on their bill date.
	bill := func(doctor, doctorName, status, date, paidAt string, lines [][3]any) {
		v := visit(doctor)
		id := one(`INSERT INTO bills (facility_id, visit_id, number, patient_id, patient_name, patient_age_label, doctor_id, doctor_name, bill_date, status, paid_at)
			VALUES ($1, $2, $3, $4, 'Rendra', '6 yr', $5, $6, $7::date, $8, NULLIF($9, '')::timestamptz) RETURNING id::text`,
			fac, v, fmt.Sprintf("R-%d", slot), pat, doctor, doctorName, date, status, paidAt)
		for _, l := range lines {
			exec(`INSERT INTO bill_lines (bill_id, facility_id, kind, label, amount, covered) VALUES ($1, $2, $3, 'x', $4, $5)`, id, fac, l[0], l[1], l[2])
		}
		if status == "paid" {
			exec(`INSERT INTO bill_payments (bill_id, facility_id, method, due, received, change_amount, paid_at) VALUES ($1, $2, 'qris', 0, 0, 0, $3::timestamptz)`, id, fac, paidAt)
		}
	}
	bill(docA, "dr. Anindya", "paid", "2026-11-23", "2026-11-23T03:00:00Z", [][3]any{{"consultation", 150000, false}, {"lab", 75000, false}, {"medicine", 40000, false}, {"document", 25000, false}, {"other", 10000, false}})
	bill(docA, "dr. Anindya", "paid", "2026-11-24", "2026-11-24T03:00:00Z", [][3]any{{"consultation", 150000, true}})
	bill(docB, "dr. Budi", "paid", "2026-11-29", "2026-11-29T16:59:59Z", [][3]any{{"consultation", 100000, false}}) // 23:59:59 WIB on the 29th: in
	bill(docB, "dr. Budi", "paid", "2026-11-29", "2026-11-29T17:00:00Z", [][3]any{{"consultation", 999999, false}}) // 00:00 WIB on the 30th: out
	bill(docB, "dr. Budi", "open", "2026-11-25", "", [][3]any{{"consultation", 60000, false}, {"lab", 15000, true}})
	bill(docB, "dr. Budi", "open", "2026-12-05", "", [][3]any{{"consultation", 777777, false}}) // open, out of range
	recap := func(tok, q string) (int, map[string]any, string) {
		return do("GET", "/api/v1/billing/recap?"+q, tok, nil)
	}
	code, rc, _ := recap("finance", "from=2026-11-23&to=2026-11-29")
	if code != 200 {
		t.Fatalf("recap: %d %v", code, rc)
	}
	rows := rc["rows"].([]any)
	if len(rows) != 3 {
		t.Fatalf("rows (A, B and the idle doctor with zeros): %v", rows)
	}
	a, b, idle := rows[0].(map[string]any), rows[1].(map[string]any), rows[2].(map[string]any)
	if a["doctor_id"] != docA || a["visits"] != float64(2) || a["consultation"] != float64(150000) || a["lab"] != float64(75000) || a["medicines"] != float64(40000) || a["other"] != float64(35000) || a["collected"] != float64(300000) || a["covered"] != float64(150000) || a["open"] != float64(0) {
		t.Errorf("row A: %v", a)
	}
	if b["doctor_id"] != docB || b["visits"] != float64(1) || b["collected"] != float64(100000) || b["open"] != float64(60000) || b["covered"] != float64(0) {
		t.Errorf("row B (23:59 in, 00:00 out, open counted once, covered lab not payable): %v", b)
	}
	if idle["doctor_id"] != docIdle || idle["collected"] != float64(0) || idle["visits"] != float64(0) {
		t.Errorf("idle doctor: %v", idle)
	}
	if tot := rc["total"].(map[string]any); tot["visits"] != float64(3) || tot["collected"] != float64(400000) || tot["covered"] != float64(150000) || tot["open"] != float64(60000) {
		t.Errorf("total: %v", tot)
	}
	// A doctor sees only their own row; the total is their own.
	code, own, _ := recap("docB", "from=2026-11-23&to=2026-11-29&doctor_id="+docA)
	if rows := own["rows"].([]any); code != 200 || len(rows) != 1 || rows[0].(map[string]any)["doctor_id"] != docB || own["total"].(map[string]any)["collected"] != float64(100000) {
		t.Errorf("a doctor's recap: %d %v", code, own)
	}
	if code, _, _ := recap("nurse", "from=2026-11-23&to=2026-11-29"); code != 403 {
		t.Errorf("nurse recap: %d", code)
	}
	if _, o, _ := recap("other-admin", "from=2026-11-23&to=2026-11-29"); len(o["rows"].([]any)) != 1 || o["total"].(map[string]any)["collected"] != float64(0) {
		t.Errorf("another facility's recap: %v", o)
	}
	for _, q := range []string{"", "from=2026-11-23", "from=2026-11-29&to=2026-11-23", "from=2025-01-01&to=2026-11-23", "from=bad&to=2026-11-23", "from=2026-11-23&to=2026-11-29&doctor_id=x", "from=2026-11-23&to=2026-11-29&format=xml"} {
		if code, m, _ := recap("admin", q); code != 422 {
			t.Errorf("recap %q: %d %v", q, code, m)
		}
	}
	if code, _, _ := recap("admin", "from=2026-01-01&to=2026-12-31"); code != 200 {
		t.Errorf("a 365-day range: %d", code)
	}

	// CSV: header, BOM, total row, formula escaping, audit.
	exec(`UPDATE bills SET doctor_name = '=HYPERLINK("x")' WHERE doctor_id = $1`, docB)
	exec(`UPDATE users SET full_name = '=cmd|calc, "x"' WHERE id = $1`, docB)
	req := httptest.NewRequest("GET", "/api/v1/billing/recap?from=2026-11-23&to=2026-11-29&format=csv", nil)
	req.Header.Set("Authorization", "Bearer admin")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	body := rec.Body.String()
	if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/csv") || !strings.HasPrefix(body, "\ufeffDoctor,Visits paid,Consultation,Lab,Medicines,Letters and other,Collected,Covered by BPJS,Still open\n") {
		t.Fatalf("csv: %d %q", rec.Code, body)
	}
	if !strings.Contains(body, "\nTotal,3,") || strings.Contains(body, "\n=") || !strings.Contains(body, `"'=`) && !strings.Contains(body, ",'=") && !strings.Contains(body, "\n'=") {
		t.Errorf("csv total or escaping: %q", body)
	}
	for _, a := range []string{"fees.update", "tariffs.update", "bill.recap.export"} {
		if one(`SELECT count(*)::text FROM audit_logs WHERE action = $1 AND facility_id = $2`, a, fac) == "0" {
			t.Errorf("audit %s", a)
		}
	}
	for _, s := range []string{"=a", "+a", "-a", "@a", "\ta", "ok"} {
		got := csvsafe.Cell(s)
		if (s == "ok") != (got == s) {
			t.Errorf("CSVSafe(%q) = %q", s, got)
		}
	}
}
