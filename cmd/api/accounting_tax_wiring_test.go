package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	accountingservice "github.com/sangmul/medikmu-backend/internal/accounting/service"
	accountingstore "github.com/sangmul/medikmu-backend/internal/accounting/store"
	billingservice "github.com/sangmul/medikmu-backend/internal/billing/service"
	billingstore "github.com/sangmul/medikmu-backend/internal/billing/store"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

func TestTaxCenterEndToEnd(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	au := audit.NewPostgres(pool)
	billSvc := billingservice.New(billingstore.New(pool), nil, nil, nil, au)
	svc := accountingservice.New(accountingstore.New(pool), accountingBills{billSvc}, au, accountingservice.WithTaxIDKey(bytes.Repeat([]byte{9}, 32)))
	noKey := accountingservice.New(accountingstore.New(pool), accountingBills{billSvc}, au)
	principals := map[string]authctx.Principal{}
	verify := func(token string) (authctx.Principal, error) {
		if p, ok := principals[token]; ok {
			return p, nil
		}
		return authctx.Principal{}, fmt.Errorf("unknown token")
	}
	srv := httpx.NewRouter(config.Config{}, accountingMount(svc, verify))
	srvNoKey := httpx.NewRouter(config.Config{}, accountingMount(noKey, verify))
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
	mkFac := func(name string) string {
		return one(`INSERT INTO facilities (name, kind, address, city, timezone, phone) VALUES ($1, 'clinic', 'Jl. A 1', 'Jakarta', 'Asia/Jakarta', '+62217000001') RETURNING id::text`, name)
	}
	fac, fac2 := mkFac("Klinik Sehat"), mkFac("Klinik Lain")
	n := 0
	person := func(token, f, role string) string {
		n++
		id := one(`INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', $2) RETURNING id::text`, fmt.Sprintf("tx%d@x.test", n), "dr. "+token)
		exec(`INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, $3)`, id, f, role)
		principals[token] = authctx.Principal{UserID: id, FacilityID: f, Role: role}
		return id
	}
	person("admin", fac, "admin")
	person("finance", fac, "finance")
	person("staff", fac, "staff")
	d1 := person("anindya", fac, "doctor")
	d2 := person("budi", fac, "doctor")
	person("other-admin", fac2, "admin")
	outsider := person("other-doc", fac2, "doctor")

	pat := one(`INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, consent_at)
		VALUES ($1, 'RM-1', 'Dewi Anggraini', 'F', '1990-01-02', '081200000002', 'private', now()) RETURNING id::text`, fac)
	const when = `((date_trunc('month', now() AT TIME ZONE 'Asia/Jakarta') - interval '1 month' + interval '10 days 10 hours') AT TIME ZONE 'Asia/Jakarta')`
	slot := 0
	bill := func(number, doctor string, amount int) {
		slot++
		visit := one(`INSERT INTO appointments (facility_id, doctor_user_id, patient_id, starts_at, minutes, status, kind, source)
			VALUES ($1, $2, $3, date_trunc('day', now()) + ($4 || ' minutes')::interval, 15, 'done', 'inperson', 'staff') RETURNING id::text`, fac, doctor, pat, fmt.Sprint(slot*20))
		at := one(`SELECT ` + when + `::text`)
		id := one(`INSERT INTO bills (facility_id, visit_id, number, patient_id, patient_name, patient_age_label, doctor_id, doctor_name, bill_date, status, paid_at)
			VALUES ($1, $2, $3, $4, 'Dewi Anggraini', '36 th', $5, 'dr. X', ($6::timestamptz AT TIME ZONE 'Asia/Jakarta')::date, 'paid', $6) RETURNING id::text`, fac, visit, number, pat, doctor, at)
		exec(`INSERT INTO bill_lines (bill_id, facility_id, kind, label, amount, covered) VALUES ($1, $2, 'consultation', 'Consultation', $3, false)`, id, fac, amount)
		exec(`INSERT INTO bill_payments (bill_id, facility_id, method, due, received, change_amount, paid_at) VALUES ($1, $2, 'cash', $3, $3, 0, $4::timestamptz)`, id, fac, amount, at)
	}
	bill("BIL-T-1", d1, 1000000) // 70 % = 700000, tax 17500
	bill("BIL-T-2", d2, 400000)  // 70 % = 280000, tax 7000

	call := func(r http.Handler, method, path, token string, body any) (int, map[string]any, string) {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(method, path, bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		var m map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &m)
		return rec.Code, m, rec.Body.String()
	}
	do := func(method, path, token string, body any) (int, map[string]any, string) {
		return call(srv, method, path, token, body)
	}
	errCode := func(m map[string]any) string {
		e, _ := m["error"].(map[string]any)
		c, _ := e["code"].(string)
		return c
	}
	prev := one(`SELECT to_char(date_trunc('month', now() AT TIME ZONE 'Asia/Jakarta') - interval '1 month', 'YYYY-MM')`)
	year := one(`SELECT to_char(date_trunc('month', now() AT TIME ZONE 'Asia/Jakarta') - interval '1 month', 'YYYY')`)
	const base = "/api/v1/accounting/tax/"

	// Rules: not verified until a source is written down; only the admin writes.
	code, m, _ := do("GET", base+"rules", "finance", nil)
	rules := m["rules"].([]any)
	if code != 200 || len(rules) != 5 || rules[0].(map[string]any)["verified"] != false {
		t.Fatalf("rules: %d %v", code, m)
	}
	if code, _, _ := do("GET", base+"rules", "staff", nil); code != 403 {
		t.Errorf("staff reads rules: %d", code)
	}
	put := map[string]any{"rules": map[string]any{"pph21_return": map[string]any{"due_day": 20, "source": "PER-16/PJ/2016 art. 9"}, "ppn": map[string]any{"registered": true}}}
	if code, _, _ := do("PUT", base+"rules", "finance", put); code != 403 {
		t.Errorf("finance writes rules: %d", code)
	}
	if code, m, _ := do("PUT", base+"rules", "admin", map[string]any{"rules": map[string]any{"nope": map[string]any{"due_day": 1}}}); code != 422 || errCode(m) != "unknown_rule" {
		t.Errorf("unknown rule: %d %v", code, m)
	}
	code, m, _ = do("PUT", base+"rules", "admin", put)
	if r := m["rules"].([]any)[1].(map[string]any); code != 200 || r["verified"] != true || r["source"] != "PER-16/PJ/2016 art. 9" {
		t.Fatalf("save rules: %d %v", code, m)
	}
	if _, m, _ := do("GET", base+"rules", "other-admin", nil); m["rules"].([]any)[1].(map[string]any)["verified"] != false {
		t.Errorf("another facility keeps its own rules: %v", m)
	}

	// Tax IDs: validation, storage sealed, masking, who may set what.
	if code, m, _ := do("PUT", base+"doctors/"+d1+"/tax-id", "admin", map[string]any{"tax_id": "1234"}); code != 422 || errCode(m) != "invalid_tax_id" {
		t.Errorf("short tax id: %d %v", code, m)
	}
	if code, _, _ := do("PUT", base+"doctors/"+d1+"/tax-id", "finance", map[string]any{"tax_id": "3174010101800001"}); code != 403 {
		t.Errorf("finance sets: %d", code)
	}
	if code, m, _ := do("PUT", base+"doctors/"+outsider+"/tax-id", "admin", map[string]any{"tax_id": "3174010101800009"}); code != 404 || errCode(m) != "user_not_found" {
		t.Errorf("another facility's doctor: %d %v", code, m)
	}
	if code, m, _ := call(srvNoKey, "PUT", base+"doctors/"+d1+"/tax-id", "admin", map[string]any{"tax_id": "3174010101800001"}); code != 503 || errCode(m) != "encryption_not_configured" {
		t.Errorf("without a key: %d %v", code, m)
	}
	if code, m, _ := do("PUT", base+"doctors/"+d1+"/tax-id", "admin", map[string]any{"tax_id": "3174.0101.0180.0001"}); code != 200 || m["tax_id"] != "3174010101800001" {
		t.Fatalf("admin sets: %d %v", code, m)
	}
	var sealed []byte
	if err := pool.QueryRow(ctx, `SELECT sealed FROM user_tax_ids WHERE user_id = $1`, d1).Scan(&sealed); err != nil || bytes.Contains(sealed, []byte("3174")) || len(sealed) < 32 {
		t.Errorf("stored sealed: %v %d", err, len(sealed))
	}
	if code, _, _ := do("PUT", "/api/v1/me/tax-id", "staff", map[string]any{"tax_id": "3174010101800002"}); code != 403 {
		t.Errorf("staff sets own: %d", code)
	}
	if code, m, _ := do("PUT", "/api/v1/me/tax-id", "budi", map[string]any{"tax_id": "3174 0101 0180 0002"}); code != 200 || m["tax_id"] != "3174010101800002" || m["user_id"] != d2 {
		t.Errorf("own: %d %v", code, m)
	}
	if code, _, _ := do("PUT", base+"doctors/"+d1+"/tax-id", "budi", map[string]any{"tax_id": "3174010101800003"}); code != 403 {
		t.Errorf("a doctor sets a colleague's: %d", code)
	}
	// Remove, then check a doctor without one.
	if code, m, _ := do("PUT", "/api/v1/me/tax-id", "budi", map[string]any{"tax_id": ""}); code != 200 || m["tax_id"] != nil {
		t.Errorf("remove: %d %v", code, m)
	}

	// Withholding.
	q := base + "withholding?month=" + prev
	code, w, _ := do("GET", q, "finance", nil)
	rows := w["rows"].([]any)
	if code != 200 || len(rows) != 2 || w["fee"] != 980000.0 || w["held"] != 24500.0 {
		t.Fatalf("withholding: %d %v", code, w)
	}
	r0, r1 := rows[0].(map[string]any), rows[1].(map[string]any)
	if r0["doctor_id"] != d1 || r0["tax_id"] != "************0001" || r0["slip"] != "ready" || r0["fee"] != 700000.0 || r0["year_fee"] != 700000.0 || r1["tax_id"] != nil || r1["slip"] != "no_tax_id" {
		t.Errorf("rows: %v %v", r0, r1)
	}
	if mt := w["missing_tax_id"].([]any); len(mt) != 1 || mt[0] != "dr. budi" {
		t.Errorf("missing: %v", w["missing_tax_id"])
	}
	if _, w, _ := do("GET", q, "admin", nil); w["rows"].([]any)[0].(map[string]any)["tax_id"] != "3174010101800001" {
		t.Errorf("admin sees the full value: %v", w)
	}
	var reads int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE facility_id = $1 AND action = 'accounting.tax.taxid.read'`, fac).Scan(&reads); err != nil || reads != 1 {
		t.Errorf("full-value read audit rows %d %v", reads, err)
	}
	if code, _, _ := do("GET", q, "staff", nil); code != 403 {
		t.Errorf("staff: %d", code)
	}
	if _, w, _ := do("GET", q, "other-admin", nil); len(w["rows"].([]any)) != 0 {
		t.Errorf("withholding isolation: %v", w)
	}
	code, _, csv := do("GET", q+"&format=csv", "finance", nil)
	if code != 200 || !strings.HasPrefix(csv, "\ufeffDoctor,Tax ID,Fee,Held back,Slip\n") || !strings.Contains(csv, "Total,,980000,24500,") || strings.Contains(csv, "3174010101800001") {
		t.Errorf("csv: %d %q", code, csv)
	}
	if code, _, _ := do("GET", q+"&format=xml", "finance", nil); code != 422 {
		t.Errorf("format: %d", code)
	}

	// Slips: once, needs a tax ID.
	slip := map[string]any{"doctor_id": d1, "year": 2026}
	if code, m, _ := do("POST", base+"slips", "admin", map[string]any{"doctor_id": d2, "year": 2026}); code != 422 || errCode(m) != "no_tax_id" {
		t.Errorf("slip without id: %d %v", code, m)
	}
	if code, _, _ := do("POST", base+"slips", "finance", slip); code != 403 {
		t.Errorf("finance slip: %d", code)
	}
	if code, m, _ := do("POST", base+"slips", "admin", slip); code != 201 || m["sent_by"] != "dr. admin" {
		t.Errorf("slip: %d %v", code, m)
	}
	if code, m, _ := do("POST", base+"slips", "admin", slip); code != 409 || errCode(m) != "slip_already_sent" {
		t.Errorf("slip twice: %d %v", code, m)
	}

	// Payment: nothing owed until a doctor is paid, then once.
	pay := map[string]any{"month": prev, "reference": "NTPN 7A91K2LM4Q82"}
	if code, m, _ := do("POST", base+"payments", "admin", pay); code != 422 || errCode(m) != "nothing_owed" {
		t.Errorf("nothing owed: %d %v", code, m)
	}
	_, p1, _ := do("POST", "/api/v1/accounting/payouts", "admin", map[string]any{"doctor_id": d1, "month": prev})
	_, _, _ = do("POST", "/api/v1/accounting/payouts", "admin", map[string]any{"doctor_id": d2, "month": prev})
	if code, m, _ := do("POST", "/api/v1/accounting/payouts/"+p1["id"].(string)+"/pay", "admin", nil); code != 200 {
		t.Fatalf("pay payout: %d %v", code, m)
	}
	if code, _, _ := do("POST", base+"payments", "finance", pay); code != 403 {
		t.Errorf("finance pays: %d", code)
	}
	if code, m, _ := do("POST", base+"payments", "other-admin", pay); code != 422 || errCode(m) != "nothing_owed" {
		t.Errorf("another facility: %d %v", code, m)
	}
	code, tp, _ := do("POST", base+"payments", "admin", pay)
	if code != 201 || tp["amount"] != 17500.0 || tp["reference"] != "NTPN 7A91K2LM4Q82" || tp["paid_by"] != "dr. admin" {
		t.Fatalf("pay tax: %d %v", code, tp)
	}
	if code, m, _ := do("POST", base+"payments", "admin", pay); code != 409 || errCode(m) != "already_paid" {
		t.Errorf("twice: %d %v", code, m)
	}
	today := one(`SELECT to_char(now() AT TIME ZONE 'Asia/Jakarta', 'YYYY-MM-DD')`)
	from := one(`SELECT to_char(date_trunc('month', now() AT TIME ZONE 'Asia/Jakarta') - interval '1 month', 'YYYY-MM-DD')`)
	code, j, _ := do("GET", "/api/v1/accounting/journal?from="+from+"&to="+today+"&source=tax", "finance", nil)
	if code != 200 || len(j["data"].([]any)) != 1 || j["totals"].(map[string]any)["debit"] != 17500.0 {
		t.Errorf("journal: %d %v", code, j)
	}
	if code, bs, _ := do("GET", "/api/v1/accounting/reports/balance-sheet", "finance", nil); code != 200 || bs["balanced"] != true {
		t.Errorf("sheet: %d %v", code, bs)
	}
	// The payment is frozen in the database.
	if _, err := pool.Exec(ctx, `UPDATE tax_payments SET amount = 1 WHERE facility_id = $1`, fac); err == nil {
		t.Error("tax payments must not change")
	}
	if _, err := pool.Exec(ctx, `DELETE FROM tax_payments WHERE facility_id = $1`, fac); err == nil {
		t.Error("tax payments must not be deleted")
	}

	// Obligations.
	code, o, _ := do("GET", base+"obligations?month="+prev, "finance", nil)
	obs := o["obligations"].([]any)
	if code != 200 || len(obs) != 5 {
		t.Fatalf("obligations: %d %v", code, o)
	}
	if r := obs[0].(map[string]any); r["status"] != "paid" || r["done"] != true || r["amount"] != 17500.0 || r["key"] != "pph21-pay:"+prev {
		t.Errorf("pay row: %v", r)
	}
	if r := obs[1].(map[string]any); r["status"] != "not_started" || r["verified"] != true {
		t.Errorf("return row: %v", r)
	}
	if code, _, _ := do("GET", base+"obligations?month="+prev, "staff", nil); code != 403 {
		t.Errorf("staff: %d", code)
	}
	if _, o, _ := do("GET", base+"obligations?month="+prev, "other-admin", nil); o["obligations"].([]any)[0].(map[string]any)["status"] != "building" {
		t.Errorf("obligation isolation: %v", o)
	}

	// Filings and ticks.
	key := "pph21-return:" + prev
	if code, m, _ := do("POST", base+"filings", "admin", map[string]any{"key": "slips:" + year}); code != 422 || errCode(m) != "invalid_key" {
		t.Errorf("filing key: %d %v", code, m)
	}
	if code, _, _ := do("POST", base+"filings", "finance", map[string]any{"key": key}); code != 403 {
		t.Errorf("finance files: %d", code)
	}
	if code, m, _ := do("POST", base+"filings", "admin", map[string]any{"key": key, "reference": "BPE-1"}); code != 201 || m["filed_by"] != "dr. admin" {
		t.Errorf("file: %d %v", code, m)
	}
	if code, m, _ := do("POST", base+"filings", "admin", map[string]any{"key": key}); code != 409 || errCode(m) != "already_filed" {
		t.Errorf("file twice: %d %v", code, m)
	}
	if _, o, _ := do("GET", base+"obligations?month="+prev, "finance", nil); o["obligations"].([]any)[1].(map[string]any)["status"] != "filed" {
		t.Errorf("filed row: %v", o)
	}
	if _, o, _ := do("GET", base+"obligations?month="+prev, "other-admin", nil); o["obligations"].([]any)[1].(map[string]any)["status"] != "not_started" {
		t.Errorf("filing isolation: %v", o)
	}
	if code, _, _ := do("DELETE", base+"filings/pph21-return%3A"+prev, "admin", nil); code != 204 {
		t.Errorf("unfile: %d", code)
	}
	if code, _, _ := do("DELETE", base+"filings/pph21-return%3A"+prev, "admin", nil); code != 204 {
		t.Errorf("unfile again: %d", code)
	}
	tk := base + "ticks/vouchers:" + prev
	if code, m, _ := do("PUT", tk, "admin", map[string]any{"ticked": true}); code != 200 || m["ticked"] != true {
		t.Errorf("tick: %d %v", code, m)
	}
	if _, o, _ := do("GET", base+"obligations?month="+prev, "finance", nil); o["file_checks"].([]any)[2].(map[string]any)["ok"] != true {
		t.Errorf("vouchers check: %v", o)
	}
	if code, _, _ := do("PUT", base+"ticks/annual:"+year, "admin", map[string]any{"ticked": true}); code != 422 {
		t.Errorf("tick key: %d", code)
	}

	// A locked month refuses a tax payment, also straight in the database.
	exec(`INSERT INTO month_closes (facility_id, month, locked_by, locked_at) VALUES ($1, to_char(now() AT TIME ZONE 'Asia/Jakarta', 'YYYY-MM'), $2, now())`, fac, principals["admin"].UserID)
	if _, err := pool.Exec(ctx, `INSERT INTO tax_payments (facility_id, month, amount) VALUES ($1, '2020-01', 5)`, fac); err == nil {
		t.Error("the database must refuse a tax payment dated in a locked month")
	}
	var rowsAudit int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE facility_id = $1 AND action IN ('accounting.tax.payment', 'accounting.tax.slip', 'accounting.tax.filing', 'accounting.tax.rules.update', 'accounting.tax.taxid.update')`, fac).Scan(&rowsAudit); err != nil || rowsAudit < 8 {
		t.Errorf("audit rows %d %v", rowsAudit, err)
	}
}
