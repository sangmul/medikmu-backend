package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	billingservice "github.com/sangmul/medikmu-backend/internal/billing/service"
	billingstore "github.com/sangmul/medikmu-backend/internal/billing/store"
	patientviewhttp "github.com/sangmul/medikmu-backend/internal/patientview/http"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/pdf"
)

// TestPatientInvoicesEndToEnd: a parent sees the bills of a linked family member, in integer rupiah, never another account's.
func TestPatientInvoicesEndToEnd(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	au := audit.NewPostgres(pool)
	stack := newClinicalStack(pool, au, nil)
	stack.view.SetInvoices(viewInvoices{billingservice.New(billingstore.New(pool), nil, nil, nil, au)})
	principals := map[string]authctx.Principal{}
	verify := func(token string) (authctx.Principal, error) {
		if p, ok := principals[token]; ok {
			return p, nil
		}
		return authctx.Principal{}, fmt.Errorf("unknown token")
	}
	srv := httpx.NewRouter(config.Config{}, patientviewhttp.New(stack.view, verify).Mount)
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
	doc := one(`INSERT INTO users (email, password_hash, full_name) VALUES ('doc@x.test', 'x', 'dr. Anindya') RETURNING id::text`)
	account := func(token string) (user, member string) {
		user = one(`INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', 'Pengguna') RETURNING id::text`, token+"@x.test")
		member = one(`INSERT INTO family_members (user_id, full_name, relation, sex, birth_date) VALUES ($1, 'Salsabila Nur', 'child', 'F', '2024-08-14') RETURNING id::text`, user)
		principals[token] = authctx.Principal{UserID: user}
		return user, member
	}
	userA, memA := account("a")
	_, memB := account("b")
	patient := one(`INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, consent_at) VALUES ($1, 'RM-1', 'Salsabila Nur', 'F', '2024-08-14', '0812', 'private', now()) RETURNING id::text`, facA)
	stranger := one(`INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, consent_at) VALUES ($1, 'RM-2', 'Orang Lain', 'M', '1990-01-01', '0813', 'private', now()) RETURNING id::text`, facA)
	exec(`INSERT INTO patient_links (family_member_id, patient_id, facility_id, user_id, created_via, consent_at, consent_version) VALUES ($1, $2, $3, $4, 'claim', now(), 'link-v1')`, memA, patient, facA, userA)

	slot := 0
	bill := func(p, number, date, status, payer string, lines [][3]any) string {
		slot++
		v := one(`INSERT INTO appointments (facility_id, doctor_user_id, patient_id, starts_at, minutes, status) VALUES ($1, $2, $3, '2026-11-01T02:00:00Z'::timestamptz + ($4 || ' hours')::interval, 15, 'done') RETURNING id::text`, facA, doc, p, fmt.Sprint(slot))
		id := one(`INSERT INTO bills (facility_id, visit_id, number, patient_id, patient_name, patient_age_label, doctor_id, doctor_name, bill_date, payer, status, paid_at)
			VALUES ($1, $2, $3, $4, 'Salsabila Nur', '2 th', $5, 'dr. Anindya', $6::date, $7, $8, CASE WHEN $8 = 'paid' THEN '2026-11-28T05:00:00Z'::timestamptz END) RETURNING id::text`, facA, v, number, p, doc, date, payer, status)
		for _, l := range lines {
			exec(`INSERT INTO bill_lines (bill_id, facility_id, kind, label, amount, covered) VALUES ($1, $2, 'other', $3, $4, $5)`, id, facA, l[0], l[1], l[2])
		}
		return id
	}
	unpaid := bill(patient, "INV-26-000002", "2026-11-28", "open", "private", [][3]any{{"Konsultasi dokter anak", 150000, false}, {"Vaksin MR booster", 65000, false}})
	paid := bill(patient, "INV-26-000001", "2026-11-10", "paid", "private", [][3]any{{"Konsultasi dokter anak", 150000, false}})
	exec(`INSERT INTO bill_payments (bill_id, facility_id, method, due, received, change_amount, paid_at) VALUES ($1, $2, 'qris', 150000, 150000, 0, '2026-11-10T05:00:00Z')`, paid, facA)
	bpjs := bill(patient, "INV-26-000003", "2026-11-20", "paid", "bpjs", [][3]any{{"Konsultasi (BPJS)", 150000, true}})
	exec(`INSERT INTO bill_payments (bill_id, facility_id, method, due, received, change_amount) VALUES ($1, $2, 'bpjs', 0, 0, 0)`, bpjs, facA)
	foreign := bill(stranger, "INV-26-000004", "2026-11-25", "open", "private", [][3]any{{"Konsultasi", 100000, false}})

	get := func(method, path, token string) (int, map[string]any, []byte, string) {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		var m map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &m)
		return rec.Code, m, rec.Body.Bytes(), rec.Header().Get("Content-Type")
	}
	code, list, _, _ := get("GET", "/api/v1/me/invoices?family_member_id="+memA, "a")
	data, _ := list["data"].([]any)
	if code != 200 || len(data) != 3 {
		t.Fatalf("list: %d %v", code, list)
	}
	numbers := []string{}
	for _, d := range data {
		numbers = append(numbers, d.(map[string]any)["number"].(string))
	}
	if fmt.Sprint(numbers) != "[INV-26-000002 INV-26-000003 INV-26-000001]" {
		t.Errorf("newest first: %v", numbers)
	}
	first := data[0].(map[string]any)
	// Integers in the JSON text, not floats.
	raw, _ := json.Marshal(first)
	if first["status"] != "unpaid" || first["total"].(float64) != 215000 || first["paid"].(float64) != 0 || first["payer"] != "private" || first["currency"] != "IDR" || first["issued_on"] != "2026-11-28" ||
		first["facility"].(map[string]any)["name"] != "Klinik Sehat Bersama" || first["family_member_id"] != memA || len(first["lines"].([]any)) != 2 || !strings.Contains(string(raw), `"total":215000`) {
		t.Errorf("unpaid invoice: %s", raw)
	}
	bp := data[1].(map[string]any)
	if bp["payer"] != "bpjs" || bp["total"].(float64) != 0 || bp["status"] != "paid" {
		t.Errorf("a BPJS visit shows no patient share: %v", bp)
	}
	if _, l, _, _ := get("GET", "/api/v1/me/invoices?family_member_id="+memA+"&status=unpaid", "a"); len(l["data"].([]any)) != 1 {
		t.Errorf("unpaid filter: %v", l)
	}
	if _, l, _, _ := get("GET", "/api/v1/me/invoices?family_member_id="+memA+"&status=paid&limit=1", "a"); len(l["data"].([]any)) != 1 || l["next_cursor"] == nil {
		t.Errorf("paid filter and paging: %v", l)
	}
	if c, _, _, _ := get("GET", "/api/v1/me/invoices?family_member_id="+memA+"&status=bogus", "a"); c != 422 {
		t.Errorf("bad status: %d", c)
	}
	if c, _, _, _ := get("GET", "/api/v1/me/invoices", "a"); c != 422 {
		t.Errorf("no member: %d", c)
	}
	if c, _, _, _ := get("GET", "/api/v1/me/invoices?family_member_id="+memB, "a"); c != 404 {
		t.Errorf("another account's member: %d", c)
	}
	if _, l, _, _ := get("GET", "/api/v1/me/invoices?family_member_id="+memB, "b"); len(l["data"].([]any)) != 0 {
		t.Errorf("an unlinked member has no invoices: %v", l)
	}

	// Detail.
	code, d, _, _ := get("GET", "/api/v1/me/invoices/"+paid, "a")
	pays, _ := d["payments"].([]any)
	if code != 200 || len(pays) != 1 || pays[0].(map[string]any)["method"] != "qris" || pays[0].(map[string]any)["amount"].(float64) != 150000 || d["paid"].(float64) != 150000 || pays[0].(map[string]any)["id"] == "" {
		t.Errorf("paid detail: %d %v", code, d)
	}
	if _, d, _, _ = get("GET", "/api/v1/me/invoices/"+unpaid, "a"); len(d["payments"].([]any)) != 0 {
		t.Errorf("unpaid has no payments: %v", d)
	}
	for name, tc := range map[string]struct{ path, token string }{
		"another account": {"/api/v1/me/invoices/" + paid, "b"}, "another patient of the same facility": {"/api/v1/me/invoices/" + foreign, "a"},
		"unknown":  {"/api/v1/me/invoices/00000000-0000-0000-0000-000000000000", "a"},
		"not uuid": {"/api/v1/me/invoices/abc", "a"}, "receipt of another account": {"/api/v1/me/invoices/" + paid + "/receipt", "b"},
	} {
		if c, e, _, _ := get("GET", tc.path, tc.token); c != 404 || e["error"].(map[string]any)["code"] != "invoice_not_found" {
			t.Errorf("%s: %d %v", name, c, e)
		}
	}

	// Receipt: paid only.
	if c, e, _, _ := get("GET", "/api/v1/me/invoices/"+unpaid+"/receipt", "a"); c != 409 || e["error"].(map[string]any)["code"] != "invoice_not_paid" {
		t.Errorf("receipt of an unpaid invoice: %d %v", c, e)
	}
	c, _, body, ct := get("GET", "/api/v1/me/invoices/"+paid+"/receipt", "a")
	if c != 200 || ct != "application/pdf" {
		t.Fatalf("receipt: %d %s", c, ct)
	}
	text, err := pdf.ExtractText(body)
	if err != nil {
		t.Fatal(err)
	}
	text = strings.Join(strings.Fields(text), " ")
	for _, want := range []string{"Kwitansi", "INV-26-000001", "Klinik Sehat Bersama", "QRIS", "Rp 150.000", "Total dibayar:"} {
		if !strings.Contains(text, want) {
			t.Errorf("receipt lacks %q: %s", want, text)
		}
	}

	// Paying from the app is reserved: 501 for the owner, 404 for anyone else.
	if c, e, _, _ := get("POST", "/api/v1/me/invoices/"+unpaid+"/payments", "a"); c != 501 || e["error"].(map[string]any)["code"] != "not_implemented" {
		t.Errorf("pay: %d %v", c, e)
	}
	if c, _, _, _ := get("POST", "/api/v1/me/invoices/"+unpaid+"/payments", "b"); c != 404 {
		t.Errorf("pay another's: %d", c)
	}
	// Staff are not patients.
	principals["staff"] = authctx.Principal{UserID: doc, FacilityID: facA, Role: "doctor"}
	if c, _, _, _ := get("GET", "/api/v1/me/invoices?family_member_id="+memA, "staff"); c != 403 {
		t.Errorf("staff: %d", c)
	}

	// Audit: list, detail and receipt are recorded against the facility, with ids only.
	for _, a := range []string{"invoice.list", "invoice.view", "invoice.receipt"} {
		if one(`SELECT count(*)::text FROM audit_logs WHERE action = $1 AND facility_id = $2`, a, facA) == "0" {
			t.Errorf("no audit row for %s", a)
		}
	}
}
