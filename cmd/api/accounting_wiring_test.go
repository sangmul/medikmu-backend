package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	accountingdomain "github.com/sangmul/medikmu-backend/internal/accounting/domain"
	accountingservice "github.com/sangmul/medikmu-backend/internal/accounting/service"
	accountingstore "github.com/sangmul/medikmu-backend/internal/accounting/store"
	billingservice "github.com/sangmul/medikmu-backend/internal/billing/service"
	billingstore "github.com/sangmul/medikmu-backend/internal/billing/store"
	pharmacyservice "github.com/sangmul/medikmu-backend/internal/pharmacy/service"
	pharmacystore "github.com/sangmul/medikmu-backend/internal/pharmacy/store"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// diagBills is the real billing feed with a fixed diagnosis per bill number (the records module is not under test here).
type diagBills struct {
	accountingBills
	dx map[string][]accountingdomain.Dx
}

func (d diagBills) Diagnoses(_ context.Context, _ string, b accountingdomain.PaidBill) ([]accountingdomain.Dx, error) {
	return d.dx[b.Number], nil
}

func TestAccountingEndToEnd(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	au := audit.NewPostgres(pool)
	billSvc := billingservice.New(billingstore.New(pool), nil, nil, nil, au)
	bills := diagBills{accountingBills{billSvc}, map[string][]accountingdomain.Dx{
		"BIL-26-00001": {{Code: "J06.9", Title: "Acute upper respiratory infection, unspecified", Primary: true}},
		"BIL-26-00002": {{Code: "", Title: "free text", Primary: true}},
	}}
	svc := accountingservice.New(accountingstore.New(pool), bills, au)
	principals := map[string]authctx.Principal{}
	verify := func(token string) (authctx.Principal, error) {
		if p, ok := principals[token]; ok {
			return p, nil
		}
		return authctx.Principal{}, fmt.Errorf("unknown token")
	}
	srv := httpx.NewRouter(config.Config{}, accountingMount(svc, verify))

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
		id := one(`INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', $2) RETURNING id::text`, fmt.Sprintf("a%d@x.test", n), "Pegawai "+token)
		exec(`INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, $3)`, id, f, role)
		principals[token] = authctx.Principal{UserID: id, FacilityID: f, Role: role}
		return id
	}
	person("admin", fac, "admin")
	person("finance", fac, "finance")
	person("staff", fac, "staff")
	person("doctor", fac, "doctor")
	person("admin2", fac2, "admin")
	doc := person("doc", fac, "doctor")

	// Paid bills, seeded as billing would leave them. Paid at today's local noon-ish (now) so every window sees them.
	pat := one(`INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, consent_at)
		VALUES ($1, 'RM-1', 'Dewi Anggraini', 'F', '1990-01-02', '081200000002', 'bpjs', now()) RETURNING id::text`, fac)
	slot := 0
	bill := func(number, method string, status string, lines ...[3]any) string {
		slot++
		visit := one(`INSERT INTO appointments (facility_id, doctor_user_id, patient_id, starts_at, minutes, status, kind, source)
			VALUES ($1, $2, $3, date_trunc('day', now()) + ($4 || ' minutes')::interval, 15, 'done', 'inperson', 'staff') RETURNING id::text`, fac, doc, pat, fmt.Sprint(slot*20))
		id := one(`INSERT INTO bills (facility_id, visit_id, number, patient_id, patient_name, patient_age_label, doctor_id, doctor_name, bill_date, payer, status, paid_at)
			VALUES ($1, $2, $3, $4, 'Dewi Anggraini', '36 th', $5, 'dr. A', (now() AT TIME ZONE 'Asia/Jakarta')::date, 'bpjs', $6, CASE WHEN $6 = 'paid' THEN now() END) RETURNING id::text`, fac, visit, number, pat, doc, status)
		var due int64
		for _, l := range lines {
			exec(`INSERT INTO bill_lines (bill_id, facility_id, kind, label, amount, covered) VALUES ($1, $2, $3, 'x', $4, $5)`, id, fac, l[0], l[1], l[2])
			if l[2] == false {
				due += int64(l[1].(int))
			}
		}
		if status == "paid" {
			exec(`INSERT INTO bill_payments (bill_id, facility_id, method, due, received, change_amount) VALUES ($1, $2, $3, $4, $4, 0)`, id, fac, method, due)
		}
		return id
	}
	b1 := bill("BIL-26-00001", "cash", "paid", [3]any{"consultation", 150000, true}, [3]any{"other", 35000, false})
	b2 := bill("BIL-26-00002", "qris", "paid", [3]any{"consultation", 90000, true}, [3]any{"medicine", 10000, false})
	b3 := bill("BIL-26-00003", "cash", "paid", [3]any{"lab", 60000, false})
	bill("BIL-26-00004", "", "open", [3]any{"consultation", 50000, false})

	do := func(method, path, token string, body any) (int, map[string]any) {
		var rd *bytes.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			rd = bytes.NewReader(raw)
		} else {
			rd = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, rd)
		req.Header.Set("Authorization", "Bearer "+token)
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
	today := one(`SELECT to_char(now() AT TIME ZONE 'Asia/Jakarta', 'YYYY-MM-DD')`)
	win := "from=" + today + "&to=" + today

	// Roles on every endpoint.
	reads := []string{"/accounting/accounts", "/accounting/journal?" + win, "/accounting/reports/profit-and-loss?" + win, "/accounting/reports/balance-sheet", "/accounting/overview",
		"/accounting/day-close/" + today, "/accounting/day-closes", "/accounting/claims/unclaimed", "/accounting/claims"}
	for _, p := range reads {
		for _, tok := range []string{"staff", "doctor"} {
			if code, _ := do("GET", "/api/v1"+p, tok, nil); code != 403 {
				t.Errorf("%s reads %s: %d", tok, p, code)
			}
		}
		for _, tok := range []string{"admin", "finance"} {
			if code, m := do("GET", "/api/v1"+p, tok, nil); code != 200 {
				t.Errorf("%s reads %s: %d %v", tok, p, code, m)
			}
		}
		if code, _ := do("GET", "/api/v1"+p, "nobody", nil); code != 401 {
			t.Errorf("anonymous %s: %d", p, code)
		}
	}
	writes := map[string]any{"/accounting/journal/entries": map[string]any{}, "/accounting/journal/entries/bill:x/reverse": nil, "/accounting/day-close/" + today: map[string]any{"counted_cash": 0},
		"/accounting/claims": map[string]any{"items": []any{}}, "/accounting/claims/x/submit": nil, "/accounting/claims/x/mark-paid": nil}
	for p, body := range writes {
		for _, tok := range []string{"finance", "staff", "doctor"} {
			if code, _ := do("POST", "/api/v1"+p, tok, body); code != 403 {
				t.Errorf("%s writes %s: %d", tok, p, code)
			}
		}
	}

	// Journal derived from the bills: cash basis, open bill absent.
	code, j := do("GET", "/api/v1/accounting/journal?"+win, "finance", nil)
	if code != 200 || len(j["data"].([]any)) != 3 {
		t.Fatalf("journal: %d %v", code, j)
	}
	tot := j["totals"].(map[string]any)
	if tot["debit"] != tot["credit"] || tot["debit"].(float64) != 185000+100000+60000 {
		t.Errorf("totals %v", tot)
	}
	if code, m := do("GET", "/api/v1/accounting/journal?"+win+"&source=visit_bills&account=1200", "finance", nil); code != 200 || len(m["data"].([]any)) != 2 {
		t.Errorf("account filter: %d %v", code, m)
	}
	// Another facility sees none of it.
	if code, m := do("GET", "/api/v1/accounting/journal?"+win, "admin2", nil); code != 200 || len(m["data"].([]any)) != 0 {
		t.Errorf("isolation: %d %v", code, m)
	}
	if code, m := do("GET", "/api/v1/accounting/journal?from=bad&to=bad", "admin", nil); code != 422 || errCode(m) != "invalid_request" {
		t.Errorf("bad range: %d %v", code, m)
	}

	// Manual entry, reversal, isolation of the reversal.
	code, e := do("POST", "/api/v1/accounting/journal/entries", "admin", map[string]any{"memo": "November rent", "ref": "RENT-11",
		"lines": []map[string]any{{"account": "5300", "debit": 6000000, "credit": 0}, {"account": "1120", "debit": 0, "credit": 6000000}}})
	if code != 201 || e["auto"] != false || e["source"] != "manual" {
		t.Fatalf("entry: %d %v", code, e)
	}
	if code, m := do("POST", "/api/v1/accounting/journal/entries", "admin", map[string]any{"memo": "Unbalanced", "lines": []map[string]any{{"account": "5300", "debit": 10, "credit": 0}, {"account": "1120", "debit": 0, "credit": 9}}}); code != 422 || errCode(m) != "entry_unbalanced" {
		t.Errorf("unbalanced: %d %v", code, m)
	}
	eid := e["id"].(string)
	if code, m := do("POST", "/api/v1/accounting/journal/entries/"+eid+"/reverse", "admin2", nil); code != 404 || errCode(m) != "entry_not_found" {
		t.Errorf("another facility reverses: %d %v", code, m)
	}
	if code, m := do("POST", "/api/v1/accounting/journal/entries/bill:"+b3+"/reverse", "admin2", nil); code != 404 {
		t.Errorf("another facility reverses a bill: %d %v", code, m)
	}
	if code, r := do("POST", "/api/v1/accounting/journal/entries/"+eid+"/reverse", "admin", nil); code != 201 || r["reverses"] != eid {
		t.Errorf("reverse: %d %v", code, r)
	}
	if code, m := do("POST", "/api/v1/accounting/journal/entries/"+eid+"/reverse", "admin", nil); code != 409 || errCode(m) != "already_reversed" {
		t.Errorf("reverse twice: %d %v", code, m)
	}
	// The append-only guard holds in the database.
	if _, err := pool.Exec(ctx, `UPDATE journal_manual_entries SET memo = 'x' WHERE facility_id = $1`, fac); err == nil {
		t.Error("manual entries must not be updatable")
	}
	if _, err := pool.Exec(ctx, `DELETE FROM journal_manual_lines WHERE facility_id = $1`, fac); err == nil {
		t.Error("manual lines must not be deletable")
	}

	// Reports.
	code, pl := do("GET", "/api/v1/accounting/reports/profit-and-loss?"+win, "finance", nil)
	if code != 200 || pl["total_revenue"].(float64) != 345000 || pl["total_expenses"].(float64) != 0 || pl["net_profit"].(float64) != 345000 {
		t.Errorf("pnl: %d %v", code, pl)
	}
	code, bs := do("GET", "/api/v1/accounting/reports/balance-sheet", "finance", nil)
	if code != 200 || bs["balanced"] != true || bs["total_assets"].(float64) != 345000 {
		t.Errorf("sheet: %d %v", code, bs)
	}
	code, ov := do("GET", "/api/v1/accounting/overview?days=7", "finance", nil)
	if code != 200 || ov["open_bills"].(float64) != 1 || ov["receivable_bpjs"].(float64) != 240000 || len(ov["sales_per_day"].([]any)) != 7 {
		t.Errorf("overview: %d %v", code, ov)
	}

	// Day close.
	code, dc := do("GET", "/api/v1/accounting/day-close/"+today, "finance", nil)
	fig := dc["figures"].(map[string]any)
	if code != 200 || dc["close"] != nil || fig["cash"].(float64) != 95000 || fig["qris"].(float64) != 10000 || fig["insurers"].(float64) != 240000 || fig["fees"].(float64) != 70 || fig["open_bills"].(float64) != 1 {
		t.Errorf("figures: %d %v", code, dc)
	}
	if code, m := do("POST", "/api/v1/accounting/day-close/"+today, "admin", map[string]any{"counted_cash": 90000}); code != 422 || errCode(m) != "reason_required" {
		t.Errorf("reason: %d %v", code, m)
	}
	if code, m := do("POST", "/api/v1/accounting/day-close/"+today, "admin", map[string]any{"counted_cash": 90000.5}); code != 422 {
		t.Errorf("fractional: %d %v", code, m)
	}
	code, cl := do("POST", "/api/v1/accounting/day-close/"+today, "admin", map[string]any{"counted_cash": 90000, "reason": "Kembalian kurang"})
	if code != 201 || cl["difference"].(float64) != -5000 || cl["needs_review"] != false || cl["closed_by"].(map[string]any)["name"] != "Pegawai admin" {
		t.Fatalf("close: %d %v", code, cl)
	}
	if code, m := do("POST", "/api/v1/accounting/day-close/"+today, "admin", map[string]any{"counted_cash": 95000}); code != 409 || errCode(m) != "day_already_closed" {
		t.Errorf("close twice: %d %v", code, m)
	}
	if code, m := do("POST", "/api/v1/accounting/day-close/"+today, "admin2", map[string]any{"counted_cash": 0}); code != 201 {
		t.Errorf("another facility closes the same day: %d %v", code, m)
	}
	if code, l := do("GET", "/api/v1/accounting/day-closes", "finance", nil); code != 200 || len(l["data"].([]any)) != 1 {
		t.Errorf("list closes: %d %v", code, l)
	}
	if code, m := do("GET", "/api/v1/accounting/journal?"+win+"&source=day_close", "finance", nil); code != 200 || len(m["data"].([]any)) != 1 {
		t.Errorf("close entry: %d %v", code, m)
	}
	if code, bs := do("GET", "/api/v1/accounting/reports/balance-sheet", "finance", nil); code != 200 || bs["balanced"] != true {
		t.Errorf("sheet after close: %d %v", code, bs)
	}

	// Claims.
	code, un := do("GET", "/api/v1/accounting/claims/unclaimed", "finance", nil)
	if code != 200 || len(un["data"].([]any)) != 2 {
		t.Fatalf("unclaimed: %d %v", code, un)
	}
	problems := 0
	for _, it := range un["data"].([]any) {
		if it.(map[string]any)["claim_problem"] != nil {
			problems++
		}
	}
	if problems != 1 {
		t.Errorf("one item has no ICD-10: %v", un)
	}
	if code, m := do("POST", "/api/v1/accounting/claims", "admin", map[string]any{"items": []map[string]any{{"kind": "bill", "id": b1}, {"kind": "bill", "id": b2}}}); code != 422 || errCode(m) != "claim_blocked" {
		t.Errorf("blocked: %d %v", code, m)
	}
	if code, m := do("POST", "/api/v1/accounting/claims", "admin2", map[string]any{"items": []map[string]any{{"kind": "bill", "id": b1}}}); code != 422 {
		t.Errorf("another facility's bill: %d %v", code, m)
	}
	code, cm := do("POST", "/api/v1/accounting/claims", "admin", map[string]any{"items": []map[string]any{{"kind": "bill", "id": b1}}})
	if code != 201 || cm["status"] != "draft" || cm["total"].(float64) != 150000 || !strings.HasPrefix(cm["number"].(string), "CLM-") || !strings.HasSuffix(cm["number"].(string), "-0001") {
		t.Fatalf("claim: %d %v", code, cm)
	}
	cid := cm["id"].(string)
	if dx := cm["items"].([]any)[0].(map[string]any)["dx"].([]any); len(dx) != 1 || dx[0].(map[string]any)["code"] != "J06.9" {
		t.Errorf("dx snapshot: %v", cm["items"])
	}
	if code, m := do("POST", "/api/v1/accounting/claims", "admin", map[string]any{"items": []map[string]any{{"kind": "bill", "id": b1}}}); code != 409 || errCode(m) != "item_already_claimed" {
		t.Errorf("claim twice: %d %v", code, m)
	}
	if code, m := do("GET", "/api/v1/accounting/claims/"+cid, "admin2", nil); code != 404 || errCode(m) != "claim_not_found" {
		t.Errorf("another facility reads the claim: %d %v", code, m)
	}
	if code, m := do("POST", "/api/v1/accounting/claims/"+cid+"/mark-paid", "admin", nil); code != 409 || errCode(m) != "invalid_transition" {
		t.Errorf("paid from draft: %d %v", code, m)
	}
	if code, m := do("POST", "/api/v1/accounting/claims/"+cid+"/submit", "admin2", nil); code != 404 {
		t.Errorf("another facility submits: %d %v", code, m)
	}
	if code, m := do("POST", "/api/v1/accounting/claims/"+cid+"/submit", "admin", nil); code != 200 || m["status"] != "submitted" {
		t.Errorf("submit: %d %v", code, m)
	}
	if code, m := do("POST", "/api/v1/accounting/claims/"+cid+"/mark-paid", "admin", map[string]any{"reference": "P-CARE-77812"}); code != 200 || m["status"] != "paid" || m["paid_at"] == nil {
		t.Errorf("paid: %d %v", code, m)
	}
	if code, l := do("GET", "/api/v1/accounting/claims?status=paid", "finance", nil); code != 200 || len(l["data"].([]any)) != 1 {
		t.Errorf("list claims: %d %v", code, l)
	}
	if code, l := do("GET", "/api/v1/accounting/claims", "admin2", nil); code != 200 || len(l["data"].([]any)) != 0 {
		t.Errorf("claims isolation: %d %v", code, l)
	}
	if code, m := do("GET", "/api/v1/accounting/journal?"+win+"&source=bpjs_claims", "finance", nil); code != 200 || len(m["data"].([]any)) != 1 {
		t.Errorf("claim entry: %d %v", code, m)
	}
	if code, bs := do("GET", "/api/v1/accounting/reports/balance-sheet", "finance", nil); code != 200 || bs["balanced"] != true {
		t.Errorf("sheet after claim: %d %v", code, bs)
	}

	// Audit rows: ids and amounts only.
	var n2 int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE facility_id = $1 AND action LIKE 'accounting.%'`, fac).Scan(&n2); err != nil || n2 != 6 {
		t.Errorf("audit rows %d %v", n2, err)
	}
}

func TestAccountingMonthLockEndToEnd(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	au := audit.NewPostgres(pool)
	billSvc := billingservice.New(billingstore.New(pool), nil, nil, nil, au)
	svc := accountingservice.New(accountingstore.New(pool), accountingBills{billSvc}, au, accountingservice.WithInventory(accountingInventory{pharmacyservice.New(pharmacystore.New(pool), au)}))
	principals := map[string]authctx.Principal{}
	verify := func(token string) (authctx.Principal, error) {
		if p, ok := principals[token]; ok {
			return p, nil
		}
		return authctx.Principal{}, fmt.Errorf("unknown token")
	}
	srv := httpx.NewRouter(config.Config{}, accountingMount(svc, verify))
	one := func(q string, args ...any) string {
		var s string
		if err := pool.QueryRow(ctx, q, args...).Scan(&s); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return s
	}
	fac := one(`INSERT INTO facilities (name, kind, address, city, timezone, phone) VALUES ('Klinik Sehat', 'clinic', 'Jl. A 1', 'Jakarta', 'Asia/Jakarta', '+62217000001') RETURNING id::text`)
	fac2 := one(`INSERT INTO facilities (name, kind, address, city, timezone, phone) VALUES ('Klinik Lain', 'clinic', 'Jl. B 1', 'Jakarta', 'Asia/Jakarta', '+62217000002') RETURNING id::text`)
	n := 0
	person := func(token, f, role string) {
		n++
		id := one(`INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', $2) RETURNING id::text`, fmt.Sprintf("m%d@x.test", n), "Pegawai "+token)
		if _, err := pool.Exec(ctx, `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, $3)`, id, f, role); err != nil {
			t.Fatal(err)
		}
		principals[token] = authctx.Principal{UserID: id, FacilityID: f, Role: role}
	}
	person("admin", fac, "admin")
	person("admin-b", fac, "admin")
	person("finance", fac, "finance")
	person("other", fac2, "admin")
	do := func(method, path, token string, body any) (int, map[string]any) {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(method, path, bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+token)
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
	prev := one(`SELECT to_char(date_trunc('month', now() AT TIME ZONE 'Asia/Jakarta') - interval '1 month', 'YYYY-MM')`)
	cur := one(`SELECT to_char(now() AT TIME ZONE 'Asia/Jakarta', 'YYYY-MM')`)
	base := "/api/v1/accounting/months/" + prev

	if code, m := do("GET", base, "finance", nil); code != 200 || m["status"].(map[string]any)["ended"] != true || len(m["checks"].([]any)) != 8 {
		t.Fatalf("month: %d %v", code, m)
	}
	if code, _ := do("GET", base, "other", nil); code != 200 {
		t.Errorf("another facility has its own month: %d", code)
	}
	if code, m := do("POST", base+"/lock", "admin", nil); code != 409 || errCode(m) != "not_prepared" {
		t.Errorf("lock unprepared: %d %v", code, m)
	}
	if code, m := do("POST", base+"/prepare", "finance", nil); code != 422 || errCode(m) != "checks_not_ready" {
		t.Errorf("prepare with open checks: %d %v", code, m)
	}
	if code, m := do("POST", "/api/v1/accounting/months/"+cur+"/prepare", "finance", nil); code != 422 || errCode(m) != "month_not_ended" {
		t.Errorf("prepare the running month: %d %v", code, m)
	}
	if code, m := do("PUT", base+"/confirmations/days", "admin", map[string]any{"confirmed": true}); code != 422 || errCode(m) != "not_manual_check" {
		t.Errorf("tick days: %d %v", code, m)
	}
	if code, _ := do("PUT", base+"/confirmations/bank", "finance", map[string]any{"confirmed": true}); code != 403 {
		t.Errorf("finance ticks: %d", code)
	}
	for _, id := range []string{"bank", "payouts", "suppliers", "costs", "ppn"} {
		if code, m := do("PUT", base+"/confirmations/"+id, "admin", map[string]any{"confirmed": true}); code != 200 {
			t.Fatalf("tick %s: %d %v", id, code, m)
		}
	}
	code, pm := do("POST", base+"/prepare", "finance", nil)
	if code != 200 || pm["prepared_by"] == nil || pm["status"].(map[string]any)["can_prepare"] != true {
		t.Fatalf("prepare: %d %v", code, pm)
	}
	if code, m := do("POST", base+"/lock", "finance", nil); code != 403 {
		t.Errorf("finance locks: %d %v", code, m)
	}
	// A tick change clears the prepare.
	if code, m := do("PUT", base+"/confirmations/ppn", "admin", map[string]any{"confirmed": false}); code != 200 || m["prepared_by"] != nil {
		t.Errorf("untick: %d %v", code, m)
	}
	do("PUT", base+"/confirmations/ppn", "admin", map[string]any{"confirmed": true})
	if code, _ := do("POST", base+"/prepare", "admin", nil); code != 200 {
		t.Fatalf("prepare by admin: %d", code)
	}
	if code, m := do("POST", base+"/lock", "admin", nil); code != 403 || errCode(m) != "same_person" {
		t.Errorf("same person: %d %v", code, m)
	}
	if code, m := do("POST", "/api/v1/accounting/months/"+prev+"/lock", "other", nil); code != 409 || errCode(m) != "not_prepared" {
		t.Errorf("another facility cannot lock this facility's month: %d %v", code, m)
	}
	code, lm := do("POST", base+"/lock", "admin-b", nil)
	if code != 200 || lm["lock"] == nil || lm["lock"].(map[string]any)["by"].(map[string]any)["name"] != "Pegawai admin-b" {
		t.Fatalf("lock: %d %v", code, lm)
	}
	if code, m := do("POST", base+"/lock", "admin-b", nil); code != 409 || errCode(m) != "month_locked" {
		t.Errorf("lock twice: %d %v", code, m)
	}

	// The lock blocks writers dated in the month, in this facility only.
	inPrev := one(`SELECT to_char(date_trunc('month', now() AT TIME ZONE 'Asia/Jakarta') - interval '1 month' + interval '10 days 10 hours', 'YYYY-MM-DD"T"HH24:MI:SS"+07:00"')`)
	entry := map[string]any{"at": inPrev, "memo": "Late invoice", "lines": []map[string]any{{"account": "5300", "debit": 10, "credit": 0}, {"account": "1120", "debit": 0, "credit": 10}}}
	if code, m := do("POST", "/api/v1/accounting/journal/entries", "admin", entry); code != 409 || errCode(m) != "month_locked" {
		t.Errorf("entry in a locked month: %d %v", code, m)
	}
	if code, m := do("POST", "/api/v1/accounting/journal/entries", "other", entry); code != 201 {
		t.Errorf("another facility is not locked: %d %v", code, m)
	}
	day := inPrev[:10]
	if code, m := do("POST", "/api/v1/accounting/day-close/"+day, "admin", map[string]any{"counted_cash": 0}); code != 409 || errCode(m) != "month_locked" {
		t.Errorf("day close in a locked month: %d %v", code, m)
	}
	if code, m := do("PUT", base+"/confirmations/bank", "admin", map[string]any{"confirmed": false}); code != 409 || errCode(m) != "month_locked" {
		t.Errorf("untick after the lock: %d %v", code, m)
	}
	// The open month still takes entries, and the database refuses the rest even around the service.
	if code, m := do("POST", "/api/v1/accounting/journal/entries", "admin", map[string]any{"memo": "This month", "lines": entry["lines"]}); code != 201 {
		t.Errorf("open month: %d %v", code, m)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO journal_manual_entries (facility_id, at, memo) VALUES ($1, $2::timestamptz, 'sneaky')`, fac, inPrev); err == nil {
		t.Error("the database must refuse an entry in a locked month")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO day_closes (facility_id, close_date, expected_cash, counted_cash, difference, fees, needs_review) VALUES ($1, $2::date, 0, 0, 0, 0, false)`, fac, day); err == nil {
		t.Error("the database must refuse a day close in a locked month")
	}
	if _, err := pool.Exec(ctx, `UPDATE month_closes SET locked_at = NULL WHERE facility_id = $1`, fac); err == nil {
		t.Error("a lock cannot be undone")
	}
	if _, err := pool.Exec(ctx, `DELETE FROM month_closes WHERE facility_id = $1`, fac); err == nil {
		t.Error("a locked month cannot be deleted")
	}
	// A facility without any stock still answers the stock endpoints: an empty value, nothing to post.
	if code, m := do("GET", "/api/v1/accounting/inventory-value", "finance", nil); code != 200 || m["total"].(float64) != 0 || len(m["by_group"].([]any)) != 0 {
		t.Errorf("inventory value without stock: %d %v", code, m)
	}
	if code, m := do("GET", "/api/v1/accounting/stock-adjustments/unposted", "finance", nil); code != 200 || len(m["pending"].([]any)) != 0 {
		t.Errorf("unposted without stock: %d %v", code, m)
	}
	if code, m := do("POST", "/api/v1/accounting/stock-adjustments/post", "admin", map[string]any{"movement_ids": []string{"x"}}); code != 422 {
		t.Errorf("post without stock: %d %v", code, m)
	}
}

func TestDoctorPayEndToEnd(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	au := audit.NewPostgres(pool)
	billSvc := billingservice.New(billingstore.New(pool), nil, nil, nil, au)
	svc := accountingservice.New(accountingstore.New(pool), accountingBills{billSvc}, au)
	principals := map[string]authctx.Principal{}
	verify := func(token string) (authctx.Principal, error) {
		if p, ok := principals[token]; ok {
			return p, nil
		}
		return authctx.Principal{}, fmt.Errorf("unknown token")
	}
	srv := httpx.NewRouter(config.Config{}, accountingMount(svc, verify))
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
		id := one(`INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', $2) RETURNING id::text`, fmt.Sprintf("p%d@x.test", n), "dr. "+token)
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
	person("other-doc", fac2, "doctor")

	pat := one(`INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, consent_at)
		VALUES ($1, 'RM-1', 'Dewi Anggraini', 'F', '1990-01-02', '081200000002', 'private', now()) RETURNING id::text`, fac)
	slot := 0
	// A bill paid ten days into the previous month (Asia/Jakarta).
	const when = `((date_trunc('month', now() AT TIME ZONE 'Asia/Jakarta') - interval '1 month' + interval '10 days 10 hours') AT TIME ZONE 'Asia/Jakarta')`
	bill := func(number, doctor string, lines ...[3]any) {
		slot++
		visit := one(`INSERT INTO appointments (facility_id, doctor_user_id, patient_id, starts_at, minutes, status, kind, source)
			VALUES ($1, $2, $3, date_trunc('day', now()) + ($4 || ' minutes')::interval, 15, 'done', 'inperson', 'staff') RETURNING id::text`, fac, doctor, pat, fmt.Sprint(slot*20))
		id := one(`INSERT INTO bills (facility_id, visit_id, number, patient_id, patient_name, patient_age_label, doctor_id, doctor_name, bill_date, status, paid_at)
			VALUES ($1, $2, $3, $4, 'Dewi Anggraini', '36 th', $5, 'dr. X', ($6::timestamptz AT TIME ZONE 'Asia/Jakarta')::date, 'paid', $6) RETURNING id::text`, fac, visit, number, pat, doctor, one(`SELECT `+when+`::text`))
		var due int64
		for _, l := range lines {
			exec(`INSERT INTO bill_lines (bill_id, facility_id, kind, label, amount, covered) VALUES ($1, $2, $3, $4, $5, $6)`, id, fac, l[0], l[1], l[2], false)
			due += int64(l[2].(int))
		}
		exec(`INSERT INTO bill_payments (bill_id, facility_id, method, due, received, change_amount, paid_at) VALUES ($1, $2, 'cash', $3, $3, 0, $4::timestamptz)`, id, fac, due, one(`SELECT `+when+`::text`))
	}
	bill("BIL-D-1", d1, [3]any{"consultation", "Consultation", 150000}, [3]any{"other", "Injection", 45000})
	bill("BIL-D-2", d1, [3]any{"consultation", "Consultation", 100000})
	bill("BIL-D-3", d2, [3]any{"consultation", "Consultation", 200000})

	do := func(method, path, token string, body any) (int, map[string]any, string) {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(method, path, bytes.NewReader(raw))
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
	prev := one(`SELECT to_char(date_trunc('month', now() AT TIME ZONE 'Asia/Jakarta') - interval '1 month', 'YYYY-MM')`)
	cur := one(`SELECT to_char(now() AT TIME ZONE 'Asia/Jakarta', 'YYYY-MM')`)

	// Rules: defaults, then saved; an account number is refused; only the admin writes.
	if code, m, _ := do("GET", "/api/v1/accounting/pay-rules", "finance", nil); code != 200 || m["consult_share"] != 70.0 || m["updated_at"] != nil {
		t.Errorf("default rules: %d %v", code, m)
	}
	if code, _, _ := do("GET", "/api/v1/accounting/pay-rules", "staff", nil); code != 403 {
		t.Errorf("staff reads rules: %d", code)
	}
	rules := map[string]any{"consult_share": 70, "procedure_share": 100, "tax_rate": 2.5, "payout_day": 5, "bank": map[string]string{d1: "BCA ending 4821"}}
	if code, _, _ := do("PUT", "/api/v1/accounting/pay-rules", "finance", rules); code != 403 {
		t.Errorf("finance saves rules: %d", code)
	}
	if code, m, _ := do("PUT", "/api/v1/accounting/pay-rules", "admin", map[string]any{"consult_share": 70, "procedure_share": 100, "tax_rate": 2.5, "payout_day": 5, "bank": map[string]string{d1: "BCA 1234567890"}}); code != 422 || errCode(m) != "invalid_request" {
		t.Errorf("account number: %d %v", code, m)
	}
	if code, m, _ := do("PUT", "/api/v1/accounting/pay-rules", "admin", map[string]any{"consult_share": 70}); code != 422 {
		t.Errorf("missing fields: %d %v", code, m)
	}
	if code, m, _ := do("PUT", "/api/v1/accounting/pay-rules", "admin", rules); code != 200 || m["updated_at"] == nil || m["tax_rate"] != 2.5 || m["bank"].(map[string]any)[d1] != "BCA ending 4821" {
		t.Fatalf("save rules: %d %v", code, m)
	}
	if code, m, _ := do("GET", "/api/v1/accounting/pay-rules", "finance", nil); code != 200 || m["payout_day"] != 5.0 {
		t.Errorf("saved rules: %d %v", code, m)
	}
	if code, m, _ := do("GET", "/api/v1/accounting/pay-rules", "other-admin", nil); code != 200 || m["updated_at"] != nil {
		t.Errorf("another facility keeps its defaults: %d %v", code, m)
	}

	// Earnings.
	q := "/api/v1/accounting/doctor-earnings?month=" + prev
	code, e, _ := do("GET", q+"&doctor_id="+d1, "finance", nil)
	if code != 200 || e["earned"] != 220000.0 || e["tax"] != 5500.0 || e["net"] != 214500.0 || e["consult_count"] != 2.0 || e["procedure_count"] != 1.0 || len(e["visits"].([]any)) != 2 {
		t.Fatalf("earnings: %d %v", code, e)
	}
	if code, m, _ := do("GET", q, "admin", nil); code != 200 || len(m["data"].([]any)) != 2 {
		t.Errorf("summary: %d %v", code, m)
	}
	if code, m, _ := do("GET", q, "anindya", nil); code != 422 {
		t.Errorf("a doctor needs doctor_id: %d %v", code, m)
	}
	if code, m, _ := do("GET", q+"&doctor_id=me", "anindya", nil); code != 200 || m["earned"] != 220000.0 {
		t.Errorf("own earnings: %d %v", code, m)
	}
	if code, m, _ := do("GET", q+"&doctor_id="+d1, "budi", nil); code != 403 || errCode(m) != "forbidden" {
		t.Errorf("a colleague's earnings: %d %v", code, m)
	}
	if code, m, _ := do("GET", q+"&doctor_id="+d1, "other-admin", nil); code != 404 || errCode(m) != "user_not_found" {
		t.Errorf("another facility's doctor: %d %v", code, m)
	}
	if code, _, _ := do("GET", q+"&doctor_id="+d1, "staff", nil); code != 403 {
		t.Errorf("staff: %d", code)
	}
	code, _, csvBody := do("GET", "/api/v1/accounting/doctor-earnings/statement?month="+prev+"&doctor_id="+d1, "anindya", nil)
	if code != 200 || !strings.HasPrefix(csvBody, "\ufeffDoctor,dr. anindya") || !strings.Contains(csvBody, "To be paid,,,,,,214500") || !strings.Contains(csvBody, "Dewi Anggraini") {
		t.Errorf("statement: %d %q", code, csvBody)
	}
	if code, _, _ := do("GET", "/api/v1/accounting/doctor-earnings/statement?month="+prev+"&doctor_id="+d1, "budi", nil); code != 403 {
		t.Errorf("a colleague's statement: %d", code)
	}
	var exports int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE facility_id = $1 AND action = 'accounting.statement.export'`, fac).Scan(&exports); err != nil || exports != 1 {
		t.Errorf("export audit rows %d %v", exports, err)
	}

	// Set aside, once, only after the month ended; then pay.
	if code, m, _ := do("POST", "/api/v1/accounting/payouts", "admin", map[string]any{"doctor_id": d1, "month": cur}); code != 409 || errCode(m) != "month_not_ended" {
		t.Errorf("running month: %d %v", code, m)
	}
	if code, _, _ := do("POST", "/api/v1/accounting/payouts", "finance", map[string]any{"doctor_id": d1, "month": prev}); code != 403 {
		t.Errorf("finance accrues: %d", code)
	}
	if code, m, _ := do("POST", "/api/v1/accounting/payouts", "other-admin", map[string]any{"doctor_id": d1, "month": prev}); code != 404 {
		t.Errorf("another facility accrues: %d %v", code, m)
	}
	code, p, _ := do("POST", "/api/v1/accounting/payouts", "admin", map[string]any{"doctor_id": d1, "month": prev})
	if code != 201 || p["earned"] != 220000.0 || p["net"] != 214500.0 || p["paid_at"] != nil || p["accrued_by"] != "dr. admin" {
		t.Fatalf("accrue: %d %v", code, p)
	}
	pid := p["id"].(string)
	if code, m, _ := do("POST", "/api/v1/accounting/payouts", "admin", map[string]any{"doctor_id": d1, "month": prev}); code != 409 || errCode(m) != "already_set_aside" {
		t.Errorf("accrue twice: %d %v", code, m)
	}
	if code, m, _ := do("POST", "/api/v1/accounting/payouts", "admin", map[string]any{"doctor_id": d2, "month": "2020-01"}); code != 422 || errCode(m) != "nothing_earned" {
		t.Errorf("nothing earned: %d %v", code, m)
	}
	if code, m, _ := do("GET", q+"&doctor_id="+d1, "anindya", nil); code != 200 || m["payout"] == nil {
		t.Errorf("earnings after accrual: %d %v", code, m)
	}
	if code, l, _ := do("GET", "/api/v1/accounting/payouts?status=set_aside", "finance", nil); code != 200 || len(l["data"].([]any)) != 1 {
		t.Errorf("list: %d %v", code, l)
	}
	if code, l, _ := do("GET", "/api/v1/accounting/payouts", "budi", nil); code != 200 || len(l["data"].([]any)) != 0 {
		t.Errorf("a colleague's payouts stay private: %d %v", code, l)
	}
	if code, l, _ := do("GET", "/api/v1/accounting/payouts", "anindya", nil); code != 200 || len(l["data"].([]any)) != 1 {
		t.Errorf("own payouts: %d %v", code, l)
	}
	if code, l, _ := do("GET", "/api/v1/accounting/payouts?doctor_id="+d1, "budi", nil); code != 403 {
		t.Errorf("another doctor's payouts: %d %v", code, l)
	}
	if code, l, _ := do("GET", "/api/v1/accounting/payouts", "other-admin", nil); code != 200 || len(l["data"].([]any)) != 0 {
		t.Errorf("payout isolation: %d %v", code, l)
	}
	if code, m, _ := do("POST", "/api/v1/accounting/payouts/"+pid+"/pay", "other-admin", nil); code != 404 || errCode(m) != "payout_not_found" {
		t.Errorf("another facility pays: %d %v", code, m)
	}
	if code, _, _ := do("POST", "/api/v1/accounting/payouts/"+pid+"/pay", "finance", nil); code != 403 {
		t.Errorf("finance pays: %d", code)
	}
	if code, m, _ := do("POST", "/api/v1/accounting/payouts/"+pid+"/pay", "admin", map[string]any{"paid_on": "2999-01-01"}); code != 422 {
		t.Errorf("future payment: %d %v", code, m)
	}
	if code, m, _ := do("POST", "/api/v1/accounting/payouts/"+pid+"/pay", "admin", nil); code != 200 || m["paid_at"] == nil || m["paid_by"] != "dr. admin" {
		t.Fatalf("pay: %d %v", code, m)
	}
	if code, m, _ := do("POST", "/api/v1/accounting/payouts/"+pid+"/pay", "admin", nil); code != 409 || errCode(m) != "already_paid" {
		t.Errorf("pay twice: %d %v", code, m)
	}
	// The payroll is in the books, and the books still balance: 220000 earned, 5500 tax held, 214500 from the bank.
	today := one(`SELECT to_char(now() AT TIME ZONE 'Asia/Jakarta', 'YYYY-MM-DD')`)
	from := one(`SELECT to_char(date_trunc('month', now() AT TIME ZONE 'Asia/Jakarta') - interval '1 month', 'YYYY-MM-DD')`)
	code, j, _ := do("GET", "/api/v1/accounting/journal?from="+from+"&to="+today+"&source=doctor_pay", "finance", nil)
	if code != 200 || len(j["data"].([]any)) != 2 || j["totals"].(map[string]any)["debit"] != 440000.0 {
		t.Errorf("journal: %d %v", code, j)
	}
	if code, bs, _ := do("GET", "/api/v1/accounting/reports/balance-sheet", "finance", nil); code != 200 || bs["balanced"] != true {
		t.Errorf("sheet: %d %v", code, bs)
	}
	// Payouts are frozen in the database.
	if _, err := pool.Exec(ctx, `UPDATE doctor_payouts SET earned = 1, net = 1 - tax WHERE id = $1`, pid); err == nil {
		t.Error("payout amounts must not change")
	}
	if _, err := pool.Exec(ctx, `DELETE FROM doctor_payouts WHERE id = $1`, pid); err == nil {
		t.Error("payouts must not be deleted")
	}
	var rows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE facility_id = $1 AND action IN ('accounting.payout.accrue', 'accounting.payout.pay', 'accounting.payrules.update')`, fac).Scan(&rows); err != nil || rows != 3 {
		t.Errorf("audit rows %d %v", rows, err)
	}
}
