package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"testing"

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

// The stock endpoints of accounting read the pharmacy's stock through the pharmacy service, per facility.
func TestAccountingInventoryEndToEnd(t *testing.T) {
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
	facility := func(name string) string {
		return one(`INSERT INTO facilities (name, kind, address, city, timezone, phone) VALUES ($1, 'clinic', 'Jl. A 1', 'Jakarta', 'Asia/Jakarta', '+62217000001') RETURNING id::text`, name)
	}
	n := 0
	person := func(token, f, role string) string {
		n++
		id := one(`INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', $2) RETURNING id::text`, fmt.Sprintf("inv%d@x.test", n), "Pegawai "+token)
		if _, err := pool.Exec(ctx, `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, $3)`, id, f, role); err != nil {
			t.Fatal(err)
		}
		principals[token] = authctx.Principal{UserID: id, FacilityID: f, Role: role}
		return id
	}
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
	withStock, empty, other := facility("Klinik Berstok"), facility("Klinik Kosong"), facility("Klinik Lain")
	adminID := person("admin", withStock, "admin")
	person("finance", withStock, "finance")
	person("emptyAdmin", empty, "admin")
	person("otherAdmin", other, "admin")

	// withStock: two groups, one batch without a cost, one expired and one quarantined batch (left out), and a counted loss of 2 at 1000.
	addProduct := func(f, name, grp string, controlled bool) string {
		kind := "NULL"
		if controlled {
			kind = "'narcotic'"
		}
		return one(fmt.Sprintf(`INSERT INTO products (facility_id, name, grp, unit, price, rx_only, controlled, controlled_kind) VALUES ($1, $2, $3, 'tablet', 5000, $4, $4, %s) RETURNING id::text`, kind), f, name, grp, controlled)
	}
	addBatch := func(f, prod, no, expiry string, qty int, cost *int64, quarantined bool) string {
		q := ""
		if quarantined {
			q = ", quarantine_reason, quarantined_at"
		}
		v := ""
		if quarantined {
			v = ", 'recall', now()"
		}
		return one(fmt.Sprintf(`INSERT INTO batches (facility_id, product_id, batch_no, expiry, qty, unit_cost%s) VALUES ($1, $2, $3, $4::date, $5, $6%s) RETURNING id::text`, q, v), f, prod, no, expiry, qty, cost)
	}
	c := func(v int64) *int64 { return &v }
	para, amox, morf := addProduct(withStock, "Parasetamol", "Analgesik", false), addProduct(withStock, "Amoksisilin", "Antibiotik", false), addProduct(withStock, "Morfin", "Narkotika", true)
	addBatch(withStock, para, "P1", "2099-01-01", 10, c(1000), false)      // 10000
	addBatch(withStock, amox, "A1", "2099-01-01", 5, c(2000), false)       // 10000
	addBatch(withStock, amox, "A2", "2099-01-01", 3, nil, false)           // no cost
	addBatch(withStock, para, "P0", "2000-01-01", 7, c(1000), false)       // expired
	addBatch(withStock, para, "PQ", "2099-01-01", 4, c(1000), true)        // quarantined
	b1 := addBatch(withStock, morf, "M1", "2099-01-01", 2, c(5000), false) // 10000
	_ = one(`INSERT INTO stock_movements (facility_id, product_id, batch_id, batch_no, type, qty, reason, unit_cost, by_user_id) VALUES ($1, $2, $3, 'M1', 'adjust', -2, 'count', 1000, $4) RETURNING id::text`, withStock, para, b1, adminID)
	// A busy neighbour: its stock must never show up in withStock's numbers, nor in the empty facility's.
	np := addProduct(other, "Parasetamol", "Analgesik", false)
	addBatch(other, np, "N1", "2099-01-01", 100, c(1000), false)
	otherAdmin := principals["otherAdmin"].UserID
	nb := addBatch(other, np, "N2", "2099-01-01", 1, c(1000), false)
	_ = one(`INSERT INTO stock_movements (facility_id, product_id, batch_id, batch_no, type, qty, reason, unit_cost, by_user_id) VALUES ($1, $2, $3, 'N2', 'writeoff', -1, 'rusak', 1000, $4) RETURNING id::text`, other, np, nb, otherAdmin)

	code, v := do("GET", "/api/v1/accounting/inventory-value", "finance", nil)
	if code != 200 || v["total"].(float64) != 30000 || v["products"].(float64) != 3 || v["batches"].(float64) != 4 || v["without_cost"].(float64) != 1 {
		t.Fatalf("inventory value: %d %v", code, v)
	}
	groups := v["by_group"].([]any)
	if len(groups) != 3 || groups[0].(map[string]any)["amount"].(float64) != 10000 {
		t.Errorf("by group: %v", groups)
	}
	if v["expiring"].(map[string]any)["amount"].(float64) != 0 {
		t.Errorf("nothing expires soon: %v", v["expiring"])
	}
	code, un := do("GET", "/api/v1/accounting/stock-adjustments/unposted", "finance", nil)
	pending := un["pending"].([]any)
	if code != 200 || len(pending) != 1 || pending[0].(map[string]any)["qty"].(float64) != -2 || pending[0].(map[string]any)["value"].(float64) != -2000 {
		t.Fatalf("unposted: %d %v", code, un)
	}
	id := pending[0].(map[string]any)["id"].(string)
	// The neighbour's movement id is unknown here: a facility never posts another's movement.
	if code, m := do("POST", "/api/v1/accounting/stock-adjustments/post", "admin", map[string]any{"movement_ids": []string{one(`SELECT id::text FROM stock_movements WHERE facility_id = $1`, other)}}); code != 422 {
		t.Errorf("posting another facility's movement: %d %v", code, m)
	}
	if code, m := do("POST", "/api/v1/accounting/stock-adjustments/post", "admin", map[string]any{"movement_ids": []string{id}}); code != 200 && code != 201 {
		t.Fatalf("post: %d %v", code, m)
	}
	if _, un := do("GET", "/api/v1/accounting/stock-adjustments/unposted", "finance", nil); len(un["pending"].([]any)) != 0 {
		t.Errorf("posted movement still pending: %v", un)
	}

	// The facility with no stock: zeros, not 404; the neighbour's 100 units are invisible.
	code, v = do("GET", "/api/v1/accounting/inventory-value", "emptyAdmin", nil)
	if code != 200 || v["total"].(float64) != 0 || v["batches"].(float64) != 0 || len(v["by_group"].([]any)) != 0 {
		t.Errorf("empty facility: %d %v", code, v)
	}
	if code, un := do("GET", "/api/v1/accounting/stock-adjustments/unposted", "emptyAdmin", nil); code != 200 || len(un["pending"].([]any)) != 0 {
		t.Errorf("empty facility unposted: %d %v", code, un)
	}

	// The month checks: controlled drugs exist in withStock and have not been counted yet; the empty facility has nothing to sign.
	cur := one(`SELECT to_char(now() AT TIME ZONE 'Asia/Jakarta', 'YYYY-MM')`)
	check := func(token, id string) map[string]any {
		_, m := do("GET", "/api/v1/accounting/months/"+cur, token, nil)
		for _, ch := range m["checks"].([]any) {
			if ch.(map[string]any)["id"] == id {
				return ch.(map[string]any)
			}
		}
		t.Fatalf("no check %s in %v", id, m)
		return nil
	}
	if ch := check("admin", "controlled"); ch["state"] != "open" {
		t.Errorf("controlled book before a count: %v", ch)
	}
	if ch := check("emptyAdmin", "controlled"); ch["state"] != "ready" {
		t.Errorf("controlled book without controlled drugs: %v", ch)
	}
	witness := person("witness", withStock, "nurse")
	exec := func(q string, args ...any) {
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO controlled_counts (facility_id, by_user_id, witness_user_id) VALUES ($1, $2, $3)`, withStock, adminID, witness)
	if ch := check("admin", "controlled"); ch["state"] != "ready" {
		t.Errorf("controlled book after a witnessed count: %v", ch)
	}
	addProduct(other, "Fentanil", "Narkotika", true)
	if ch := check("otherAdmin", "controlled"); ch["state"] != "open" {
		t.Errorf("another facility's count must not sign this one: %v", ch)
	}
}
