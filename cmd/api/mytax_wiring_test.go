package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	accountingservice "github.com/sangmul/medikmu-backend/internal/accounting/service"
	accountingstore "github.com/sangmul/medikmu-backend/internal/accounting/store"
	billingservice "github.com/sangmul/medikmu-backend/internal/billing/service"
	billingstore "github.com/sangmul/medikmu-backend/internal/billing/store"
	mytaxdomain "github.com/sangmul/medikmu-backend/internal/mytax/domain"
	mytaxservice "github.com/sangmul/medikmu-backend/internal/mytax/service"
	mytaxstore "github.com/sangmul/medikmu-backend/internal/mytax/store"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// testDirectory answers from the database what the auth service answers in production.
type testDirectory struct {
	pool *pgxpool.Pool
	acct *accountingservice.Service
}

func (d testDirectory) Memberships(ctx context.Context, userID string) ([]mytaxdomain.Membership, error) {
	rows, err := d.pool.Query(ctx, `SELECT m.facility_id::text, m.role, f.kind FROM memberships m JOIN facilities f ON f.id = m.facility_id WHERE m.user_id = $1::uuid`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []mytaxdomain.Membership
	for rows.Next() {
		var m mytaxdomain.Membership
		if err := rows.Scan(&m.FacilityID, &m.Role, &m.Kind); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
func (d testDirectory) Name(ctx context.Context, userID string) (string, error) {
	var n string
	err := d.pool.QueryRow(ctx, `SELECT full_name FROM users WHERE id = $1::uuid`, userID).Scan(&n)
	return n, err
}
func (d testDirectory) TaxID(ctx context.Context, userID string) (string, error) {
	return d.acct.OwnTaxID(ctx, userID)
}

func TestMyTaxEndToEnd(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	au := audit.NewPostgres(pool)
	key := bytes.Repeat([]byte{5}, 32)
	billSvc := billingservice.New(billingstore.New(pool), nil, nil, nil, au)
	acct := accountingservice.New(accountingstore.New(pool), accountingBills{billSvc}, au, accountingservice.WithTaxIDKey(key))
	svc := mytaxservice.New(mytaxstore.New(pool), testDirectory{pool, acct}, mytaxBooks{acct}, au, mytaxservice.WithKey(key))
	principals := map[string]authctx.Principal{}
	verify := func(token string) (authctx.Principal, error) {
		if p, ok := principals[token]; ok {
			return p, nil
		}
		return authctx.Principal{}, fmt.Errorf("unknown token")
	}
	srv := httpx.NewRouter(config.Config{}, mytaxMount(svc, verify), accountingMount(acct, verify))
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
	mkFac := func(name, kind string) string {
		return one(`INSERT INTO facilities (name, kind, address, city, timezone, phone) VALUES ($1, $2, 'Jl. A 1', 'Jakarta', 'Asia/Jakarta', '+62217000001') RETURNING id::text`, name, kind)
	}
	fac, solo := mkFac("Klinik Sehat", "clinic"), mkFac("Praktik Mandiri", "solo_doctor")
	n := 0
	person := func(token, f, role string) string {
		n++
		id := one(`INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', $2) RETURNING id::text`, fmt.Sprintf("mt%d@x.test", n), "dr. "+token)
		exec(`INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, $3)`, id, f, role)
		principals[token] = authctx.Principal{UserID: id, FacilityID: f, Role: role}
		return id
	}
	person("admin", fac, "admin")
	person("staff", fac, "staff")
	person("finance", fac, "finance")
	a := person("anindya", fac, "doctor")
	person("budi", fac, "doctor")
	person("solo-admin", solo, "admin")

	pat := one(`INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, consent_at)
		VALUES ($1, 'RM-1', 'Dewi Anggraini', 'F', '1990-01-02', '081200000002', 'private', now()) RETURNING id::text`, fac)
	visit := one(`INSERT INTO appointments (facility_id, doctor_user_id, patient_id, starts_at, minutes, status, kind, source)
		VALUES ($1, $2, $3, date_trunc('day', now()), 15, 'done', 'inperson', 'staff') RETURNING id::text`, fac, a, pat)
	bill := one(`INSERT INTO bills (facility_id, visit_id, number, patient_id, patient_name, patient_age_label, doctor_id, doctor_name, bill_date, status, paid_at)
		VALUES ($1, $2, 'BIL-M-1', $3, 'Dewi Anggraini', '36 th', $4, 'dr. X', (now() AT TIME ZONE 'Asia/Jakarta')::date, 'paid', now()) RETURNING id::text`, fac, visit, pat, a)
	exec(`INSERT INTO bill_lines (bill_id, facility_id, kind, label, amount, covered) VALUES ($1, $2, 'consultation', 'Consultation', 1000000, false)`, bill, fac)
	exec(`INSERT INTO bill_payments (bill_id, facility_id, method, due, received, change_amount, paid_at) VALUES ($1, $2, 'cash', 1000000, 1000000, 0, now())`, bill, fac)

	do := func(method, path, token string, body any) (int, map[string]any, *httptest.ResponseRecorder) {
		var rd *bytes.Reader
		switch b := body.(type) {
		case []byte:
			rd = bytes.NewReader(b)
		default:
			raw, _ := json.Marshal(body)
			rd = bytes.NewReader(raw)
		}
		req := httptest.NewRequest(method, path, rd)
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
	const base = "/api/v1/me/tax-return"

	// Who may open it.
	for _, tok := range []string{"admin", "staff", "finance"} {
		if code, m, _ := do("GET", base, tok, nil); code != 403 || errCode(m) != "forbidden" {
			t.Errorf("%s: %d %v", tok, code, m)
		}
	}
	if code, _, _ := do("GET", base, "nobody", nil); code != 401 {
		t.Errorf("anonymous: %d", code)
	}
	if code, m, rec := do("GET", base, "solo-admin", nil); code != 200 || m["version"] != 0.0 || rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("admin of a solo practice: %d %v", code, m)
	}
	// Defaults.
	code, m, _ := do("GET", base, "anindya", nil)
	if code != 200 || m["version"] != 0.0 || len(m["income"].([]any)) != 0 || m["family"].(map[string]any)["marital"] != "single" || m["updated_at"] != nil || m["handed_over_at"] != nil ||
		len(m["rules"].(map[string]any)["sources"].(map[string]any)) != 0 || len(m["rules"].(map[string]any)["layers"].([]any)) != 5 || len(m["done"].(map[string]any)) != 6 {
		t.Fatalf("defaults: %d %v", code, m)
	}
	if code, m, _ := do("GET", base+"?year=1999", "anindya", nil); code != 422 {
		t.Errorf("year: %d %v", code, m)
	}

	sheet := func(version int) map[string]any {
		return map[string]any{
			"version": version,
			"income": []any{
				map[string]any{"id": "i1", "section": "salary", "label": "Secret salary employer", "amount": 96000000, "counted": true, "doc_needed": "Slip 1721-A1"},
				map[string]any{"id": "i2", "section": "rent", "label": "Bank interest", "amount": 1200000, "counted": false, "doc_needed": nil}},
			"assets": []any{map[string]any{"id": "a1", "section": "cash", "label": "BCA savings", "amount": 85000000}},
			"debts":  []any{map[string]any{"id": "d1", "label": "Home loan", "amount": 320000000, "check": true}},
			"family": map[string]any{"marital": "married", "tax_id": "3174.0101.0180.0001", "spouse": "Rahmat Hidayat", "spouse_return": "separate", "bank": "BCA ending 4821", "main_source": "Doctor's practice",
				"dependants": []any{map[string]any{"id": "p1", "name": "Alya Putri", "relation": "child", "born": "2018-03-12", "no_income": true, "counts": true}}},
			"instalments": map[string]any{"label": "PPh 25 instalments", "amount": 6000000}, "last_year_assets": 241000000, "asset_note": "",
			"documents": map[string]any{"i1": "Bukti potong no. 00123"}, "done": map[string]any{"income": true},
			"rules": map[string]any{"untaxed_base": 54000000, "untaxed_married": 4500000, "untaxed_per_dependant": 4500000, "max_dependants": 3, "deductions": 6000000,
				"layers": []any{map[string]any{"up_to": 60000000, "rate": 5}, map[string]any{"up_to": 250000000, "rate": 15}, map[string]any{"up_to": nil, "rate": 25}}, "sources": map[string]any{"rates": "UU HPP art. 17"}},
		}
	}
	// Save, validation, conflict, size.
	if code, m, _ := do("PUT", base, "staff", sheet(0)); code != 403 {
		t.Errorf("staff saves: %d %v", code, m)
	}
	bad := sheet(0)
	bad["income"].([]any)[0].(map[string]any)["amount"] = -5
	bad["family"].(map[string]any)["spouse"] = ""
	code, m, _ = do("PUT", base, "anindya", bad)
	d, _ := m["error"].(map[string]any)["details"].(map[string]any)
	if code != 422 || errCode(m) != "invalid_request" || d["income[0].amount"] == nil || d["family.spouse"] == nil {
		t.Errorf("validation: %d %v", code, m)
	}
	frac := sheet(0)
	frac["income"].([]any)[0].(map[string]any)["amount"] = 1.5
	if code, m, _ := do("PUT", base, "anindya", frac); code != 422 {
		t.Errorf("fraction: %d %v", code, m)
	}
	huge := sheet(0)
	huge["asset_note"] = strings.Repeat("x", 300<<10)
	if code, m, _ := do("PUT", base, "anindya", huge); code != 413 || errCode(m) != "payload_too_large" {
		t.Errorf("size: %d %v", code, m)
	}
	code, m, _ = do("PUT", base, "anindya", sheet(0))
	if code != 200 || m["version"] != 1.0 || m["family"].(map[string]any)["tax_id"] != "3174010101800001" || m["updated_at"] == nil {
		t.Fatalf("save: %d %v", code, m)
	}
	if code, m, _ := do("PUT", base, "anindya", sheet(0)); code != 409 || errCode(m) != "version_conflict" {
		t.Errorf("conflict: %d %v", code, m)
	}
	if code, m, _ := do("PUT", base, "anindya", sheet(1)); code != 200 || m["version"] != 2.0 {
		t.Errorf("update: %d %v", code, m)
	}

	// Sealed at rest, and not joinable by facility.
	var sealed []byte
	if err := pool.QueryRow(ctx, `SELECT data FROM mytax_returns WHERE user_id = $1`, a).Scan(&sealed); err != nil || len(sealed) < 40 {
		t.Fatalf("stored: %v", err)
	}
	for _, s := range []string{"Secret salary", "96000000", "3174", "Rahmat", "BCA"} {
		if bytes.Contains(sealed, []byte(s)) {
			t.Errorf("%q found in the stored bytes", s)
		}
	}
	var cols int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns WHERE table_name = 'mytax_returns' AND column_name = 'facility_id'`).Scan(&cols); err != nil || cols != 0 {
		t.Errorf("mytax_returns must have no facility column: %d %v", cols, err)
	}

	// A colleague in the same facility sees nothing of it; the calculation is theirs.
	if code, m, _ := do("GET", base, "budi", nil); code != 200 || m["version"] != 0.0 || len(m["income"].([]any)) != 0 || m["family"].(map[string]any)["tax_id"] != "" {
		t.Errorf("colleague: %d %v", code, m)
	}
	if code, m, _ := do("GET", base+"/calculation", "budi", nil); code != 200 || m["honor"].(map[string]any)["fee"] != 0.0 || m["income"] != 0.0 {
		t.Errorf("colleague calculation: %d %v", code, m)
	}
	if code, m, _ := do("POST", base+"/handover", "budi", map[string]any{"method": "accountant"}); code != 404 || errCode(m) != "worksheet_not_found" {
		t.Errorf("colleague handover: %d %v", code, m)
	}

	// The calculation: fees from the clinic's books, 70 % of 1 000 000 and 2.5 % tax.
	code, c, rec := do("GET", base+"/calculation", "anindya", nil)
	if code != 200 || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("calculation: %d %v", code, c)
	}
	h := c["honor"].(map[string]any)
	if h["fee"] != 700000.0 || h["held"] != 17500.0 || h["rate"] != 2.5 {
		t.Errorf("honor: %v", h)
	}
	// income 700 000 + 96 000 000; deductions 6 M; untaxed K/1 63 M; taxable 27 700 000 at 5 %.
	if c["income"] != 96700000.0 || c["deductions"] != 6000000.0 || c["taxable"] != 27700000.0 || c["tax"] != 1385000.0 || c["covered"] != 6017500.0 || c["due"] != -4632500.0 ||
		c["untaxed"].(map[string]any)["status"] != "K/1" || len(c["lines"].([]any)) != 1 {
		t.Errorf("figures: %v", c)
	}
	if v := c["verified"].(map[string]any); v["rates"] != true || v["income"] != false {
		t.Errorf("verified: %v", v)
	}
	if mdocs := c["missing_docs"].([]any); len(mdocs) != 0 {
		t.Errorf("missing docs: %v", mdocs)
	}

	// Export: no-store, audited, never cached.
	code, _, rec = do("GET", base+"/worksheet?format=csv", "anindya", nil)
	if code != 200 || rec.Header().Get("Cache-Control") != "no-store" || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/csv") ||
		!strings.Contains(rec.Body.String(), "Honor from the clinic (locked),700000") || !strings.Contains(rec.Body.String(), "Secret salary employer,96000000") {
		t.Errorf("csv: %d %v %q", code, rec.Header(), rec.Body.String())
	}
	code, _, rec = do("GET", base+"/worksheet", "anindya", nil)
	if code != 200 || rec.Header().Get("Cache-Control") != "no-store" || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") || !strings.Contains(rec.Body.String(), "Personal tax worksheet, ") {
		t.Errorf("html: %d %v", code, rec.Header())
	}
	if code, _, _ := do("GET", base+"/worksheet?format=pdf", "anindya", nil); code != 422 {
		t.Errorf("format: %d", code)
	}
	if code, _, _ := do("GET", base+"/worksheet", "budi", nil); code != 200 {
		t.Errorf("a colleague's own export: %d", code)
	}

	// Handover.
	if code, m, _ := do("POST", base+"/handover", "anindya", map[string]any{"method": "post"}); code != 422 {
		t.Errorf("method: %d %v", code, m)
	}
	code, m, _ = do("POST", base+"/handover", "anindya", map[string]any{"method": "accountant"})
	if code != 200 || m["handed_over_at"] == nil {
		t.Errorf("handover: %d %v", code, m)
	}
	if _, m, _ := do("GET", base, "anindya", nil); m["handed_over_at"] == nil || m["version"] != 2.0 {
		t.Errorf("after handover: %v", m)
	}

	// The tax ID kept with accounting is offered when the worksheet has none.
	if code, m, _ := do("PUT", "/api/v1/me/tax-id", "budi", map[string]any{"tax_id": "3174010101800077"}); code != 200 {
		t.Fatalf("own tax id: %d %v", code, m)
	}
	if _, m, _ := do("GET", base, "budi", nil); m["family"].(map[string]any)["tax_id"] != "3174010101800077" {
		t.Errorf("shared tax id: %v", m["family"])
	}

	// Audit: who and when, never what.
	var actions int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE actor_id = $1 AND action IN ('mytax.update', 'mytax.export', 'mytax.handover')`, a).Scan(&actions); err != nil || actions != 5 {
		t.Errorf("audit rows %d %v", actions, err)
	}
	var leaked int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE action LIKE 'mytax.%' AND (metadata::text ILIKE '%salary%' OR metadata::text ILIKE '%3174%' OR metadata::text ILIKE '%Rahmat%')`).Scan(&leaked); err != nil || leaked != 0 {
		t.Errorf("audit rows must carry no content: %d %v", leaked, err)
	}
}
