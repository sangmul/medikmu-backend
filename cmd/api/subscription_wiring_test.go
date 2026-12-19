package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	facilitiesservice "github.com/sangmul/medikmu-backend/internal/facilities/service"
	facilitiesstore "github.com/sangmul/medikmu-backend/internal/facilities/store"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/idempotency"
	subscriptiongateway "github.com/sangmul/medikmu-backend/internal/subscription/gateway"
	subscriptionhttp "github.com/sangmul/medikmu-backend/internal/subscription/http"
	subscriptionservice "github.com/sangmul/medikmu-backend/internal/subscription/service"
	subscriptionstore "github.com/sangmul/medikmu-backend/internal/subscription/store"
)

func TestSubscriptionEndToEnd(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	au := audit.NewPostgres(pool)
	gw := subscriptiongateway.NewFake("whsec-test")
	now := time.Date(2026, 11, 29, 4, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	svc := subscriptionservice.New(subscriptionstore.New(pool), subscriptionFacilities{facilitiesservice.New(facilitiesstore.New(pool), au)}, gw, au, subscriptionservice.WithClock(clock))
	principals := map[string]authctx.Principal{}
	verify := func(token string) (authctx.Principal, error) {
		if p, ok := principals[token]; ok {
			return p, nil
		}
		return authctx.Principal{}, fmt.Errorf("unknown token")
	}
	srv := httpx.NewRouter(config.Config{}, subscriptionhttp.New(svc, verify, subscriptionhttp.WithIdempotency(idempotency.NewPostgres(pool))).Mount)
	// No gateway at all: paying answers 502.
	noGW := httpx.NewRouter(config.Config{}, subscriptionhttp.New(subscriptionservice.New(subscriptionstore.New(pool), subscriptionFacilities{facilitiesservice.New(facilitiesstore.New(pool), au)}, nil, au, subscriptionservice.WithClock(clock)), verify).Mount)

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
	fac := one(`INSERT INTO facilities (name, kind, clinic_class, address, city, timezone, phone, created_at) VALUES ('Klinik Sehat', 'clinic', 'pratama', 'Jl. A', 'Jakarta', 'Asia/Jakarta', '+62217000001', '2026-11-20T04:00:00Z') RETURNING id::text`)
	fac2 := one(`INSERT INTO facilities (name, kind, address, city, timezone, phone) VALUES ('Dokter Solo', 'solo_doctor', 'Jl. B', 'Jakarta', 'Asia/Jakarta', '+62217000002') RETURNING id::text`)
	n := 0
	person := func(token, f, role string) {
		n++
		id := one(`INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', $2) RETURNING id::text`, fmt.Sprintf("s%d@x.test", n), token)
		exec(`INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, $3)`, id, f, role)
		principals[token] = authctx.Principal{UserID: id, FacilityID: f, Role: role}
	}
	person("admin", fac, "admin")
	person("nurse", fac, "nurse")
	person("doctor", fac, "doctor")
	person("admin2", fac2, "admin")

	call := func(h http.Handler, method, path, token, key string, body []byte, sig string) (int, map[string]any) {
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		if sig != "" {
			req.Header.Set("X-Signature", sig)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var m map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &m)
		return rec.Code, m
	}
	do := func(method, path, token, key string, body any) (int, map[string]any) {
		var raw []byte
		if body != nil {
			raw, _ = json.Marshal(body)
		}
		return call(srv, method, path, token, key, raw, "")
	}
	errCode := func(m map[string]any) string {
		e, _ := m["error"].(map[string]any)
		c, _ := e["code"].(string)
		return c
	}
	hook := func(paymentID, status string, amount int64, tx string) (int, map[string]any) {
		raw, _ := json.Marshal(map[string]any{"order_id": paymentID, "transaction_status": status, "gross_amount": fmt.Sprint(amount), "transaction_id": tx, "signature_key": "secret-in-body"})
		return call(srv, "POST", "/api/v1/webhooks/payments/fake", "", "", raw, gw.Sign(raw))
	}

	// The subscription: derived licence, trial dates, who sees what.
	code, sub := do("GET", "/api/v1/subscription", "admin", "", nil)
	if code != 200 {
		t.Fatalf("get: %d %v", code, sub)
	}
	lic := sub["licence"].(map[string]any)
	trial := sub["trial"].(map[string]any)
	if lic["kind"] != "pratama" || lic["price"] != float64(4000000) || lic["paid_on"] != nil || trial["state"] != "trial" || trial["days_left"] != float64(21) || trial["ends_on"] != "2026-12-20" || trial["started_on"] != "2026-11-20" || sub["support"] != nil || sub["covered_by_facility"] != false {
		t.Errorf("subscription: %v", sub)
	}
	invs := sub["invoices"].([]any)
	if len(invs) != 1 || invs[0].(map[string]any)["number"] != "MDK-0001" || invs[0].(map[string]any)["amount"] != float64(4000000) || invs[0].(map[string]any)["item"] != "Licence: Klinik Pratama (one-time)" {
		t.Fatalf("the licence invoice: %v", invs)
	}
	licInv := invs[0].(map[string]any)["id"].(string)
	if _, sub2 := do("GET", "/api/v1/subscription", "admin", "", nil); len(sub2["invoices"].([]any)) != 1 {
		t.Error("the licence invoice is created once")
	}
	for _, tok := range []string{"nurse", "doctor"} {
		code, m := do("GET", "/api/v1/subscription", tok, "", nil)
		if code != 200 || m["covered_by_facility"] != true || m["invoices"] != nil || m["licence"].(map[string]any)["name"] != "Klinik Pratama" || m["licence"].(map[string]any)["price"] != nil {
			t.Errorf("%s sees: %d %v", tok, code, m)
		}
		if c, _ := do("GET", "/api/v1/subscription/invoices", tok, "", nil); c != 403 {
			t.Errorf("%s lists invoices: %d", tok, c)
		}
		if c, _ := do("GET", "/api/v1/subscription/invoices/"+licInv, tok, "", nil); c != 403 {
			t.Errorf("%s reads an invoice: %d", tok, c)
		}
		if c, _ := do("POST", "/api/v1/subscription/support-orders", tok, "", map[string]any{"support_id": "pro"}); c != 403 {
			t.Errorf("%s orders support: %d", tok, c)
		}
	}
	if code, m := do("GET", "/api/v1/subscription", "admin2", "", nil); code != 200 || m["licence"].(map[string]any)["kind"] != "doctor" || m["licence"].(map[string]any)["price"] != float64(2000000) {
		t.Errorf("a solo doctor's licence: %d %v", code, m)
	}
	if c, _ := do("GET", "/api/v1/subscription/invoices/"+licInv, "admin2", "", nil); c != 404 {
		t.Errorf("another facility reads the invoice: %d", c)
	}
	if c, _ := do("POST", "/api/v1/subscription/invoices/"+licInv+"/payments", "admin2", "kx", map[string]any{"method": "qris"}); c != 404 {
		t.Errorf("another facility pays the invoice: %d", c)
	}

	// Support cannot be ordered before the licence is paid.
	if c, m := do("POST", "/api/v1/subscription/support-orders", "admin", "", map[string]any{"support_id": "pro"}); c != 409 || errCode(m) != "licence_unpaid" {
		t.Errorf("support before licence: %d %v", c, m)
	}

	// Paying the licence: key required, method validated, gateway down, reuse, one pending at a time.
	pay := func(id, key string, method any) (int, map[string]any) {
		return do("POST", "/api/v1/subscription/invoices/"+id+"/payments", "admin", key, map[string]any{"method": method})
	}
	if c, m := pay(licInv, "", "qris"); c != 400 || errCode(m) != "idempotency_key_missing" {
		t.Errorf("no key: %d %v", c, m)
	}
	if c, _ := pay(licInv, "k0", "bitcoin"); c != 422 {
		t.Errorf("bad method: %d", c)
	}
	if c, m := call(noGW, "POST", "/api/v1/subscription/invoices/"+licInv+"/payments", "admin", "kg", []byte(`{"method":"qris"}`), ""); c != 502 || errCode(m) != "gateway_unavailable" {
		t.Errorf("no gateway: %d %v", c, m)
	}
	code, va := pay(licInv, "k-va", "bca_va")
	if code != 201 || va["status"] != "pending" || !strings.HasPrefix(va["va_number"].(string), "39358") || va["qr_string"] != nil || va["amount"] != float64(4000000) {
		t.Fatalf("va: %d %v", code, va)
	}
	if exp, _ := time.Parse(time.RFC3339, va["expires_at"].(string)); exp != now.Add(24*time.Hour) {
		t.Errorf("a VA lasts 24 h: %v", va["expires_at"])
	}
	if c, again := pay(licInv, "k-va-2", "bca_va"); c != 200 || again["id"] != va["id"] {
		t.Errorf("reuse the live pending payment: %d %v", c, again)
	}
	if c, replay := pay(licInv, "k-va", "bca_va"); c != 201 || replay["id"] != va["id"] {
		t.Errorf("idempotent replay: %d %v", c, replay)
	}
	code, qr := pay(licInv, "k-qr", "qris")
	if code != 201 || qr["va_number"] != nil || !strings.HasPrefix(qr["qr_string"].(string), "000201") {
		t.Fatalf("qris: %d %v", code, qr)
	}
	if exp, _ := time.Parse(time.RFC3339, qr["expires_at"].(string)); exp != now.Add(30*time.Minute) {
		t.Errorf("a QRIS lasts 30 min: %v", qr["expires_at"])
	}
	if _, old := do("GET", "/api/v1/subscription/payments/"+va["id"].(string), "admin", "", nil); old["status"] != "expired" {
		t.Errorf("a new method expires the old pending payment: %v", old["status"])
	}
	if c, _ := do("GET", "/api/v1/subscription/payments/"+qr["id"].(string), "admin2", "", nil); c != 404 {
		t.Errorf("another facility polls the payment: %d", c)
	}
	if c, m := do("GET", "/api/v1/subscription/payments/00000000-0000-0000-0000-000000000001", "admin", "", nil); c != 404 || errCode(m) != "payment_not_found" {
		t.Errorf("unknown payment: %d %v", c, m)
	}
	qrID := qr["id"].(string)

	// Webhook: signature, unknown, mismatch, settle, replay.
	raw := []byte(`{"order_id":"` + qrID + `","transaction_status":"settlement","gross_amount":"4000000"}`)
	for name, sig := range map[string]string{"none": "", "wrong": strings.Repeat("ab", 32), "not hex": "zz"} {
		if c, m := call(srv, "POST", "/api/v1/webhooks/payments/fake", "", "", raw, sig); c != 401 || errCode(m) != "invalid_signature" {
			t.Errorf("signature %s: %d %v", name, c, m)
		}
	}
	if c, m := call(srv, "POST", "/api/v1/webhooks/payments/midtrans", "", "", raw, gw.Sign(raw)); c != 401 {
		t.Errorf("a provider that is not configured: %d %v", c, m)
	}
	if c, m := hook("00000000-0000-0000-0000-0000000000aa", "settlement", 1, "t0"); c != 200 || m["ok"] != true {
		t.Errorf("unknown payment is answered 200: %d %v", c, m)
	}
	if c, _ := hook("not-a-uuid", "settlement", 1, "t0"); c != 200 {
		t.Errorf("garbage order id is answered 200: %d", c)
	}
	if c, _ := hook(qrID, "settlement", 3999999, "t1"); c != 200 {
		t.Errorf("mismatch is answered 200: %d", c)
	}
	_, p := do("GET", "/api/v1/subscription/payments/"+qrID, "admin", "", nil)
	_, inv := do("GET", "/api/v1/subscription/invoices/"+licInv, "admin", "", nil)
	if p["status"] != "pending" || inv["status"] != "unpaid" {
		t.Errorf("a wrong amount never marks paid: %v %v", p["status"], inv["status"])
	}
	if one(`SELECT flag FROM invoice_payments WHERE id = $1`, qrID) != "amount_mismatch" {
		t.Error("the payment is flagged")
	}
	if c, _ := hook(qrID, "pending", 4000000, "t2"); c != 200 {
		t.Errorf("a pending callback: %d", c)
	}
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if c, _ := hook(qrID, "settlement", 4000000, fmt.Sprintf("t-%d", i)); c != 200 {
				t.Errorf("settlement: %d", c)
			}
		}()
	}
	wg.Wait()
	_, p = do("GET", "/api/v1/subscription/payments/"+qrID, "admin", "", nil)
	_, inv = do("GET", "/api/v1/subscription/invoices/"+licInv, "admin", "", nil)
	if p["status"] != "paid" || inv["status"] != "paid" || inv["paid_on"] != "2026-11-29" || inv["payment"].(map[string]any)["id"] != qrID {
		t.Fatalf("settled: %v %v", p, inv)
	}
	if one(`SELECT count(*)::text FROM audit_logs WHERE action = 'subscription.invoice.paid' AND resource_id = $1`, licInv) != "1" {
		t.Error("the invoice is audited as paid once, whatever the replays")
	}
	if strings.Contains(one(`SELECT raw_webhook::text FROM invoice_payments WHERE id = $1`, qrID), "secret-in-body") {
		t.Error("the raw callback is stored without its signature")
	}
	_, sub = do("GET", "/api/v1/subscription", "admin", "", nil)
	if sub["licence"].(map[string]any)["paid_on"] != "2026-11-29" || sub["trial"].(map[string]any)["state"] != "licensed" || sub["trial"].(map[string]any)["days_left"] != nil {
		t.Errorf("the licence is paid: %v", sub["trial"])
	}
	if c, m := pay(licInv, "k-late", "qris"); c != 409 || errCode(m) != "invoice_already_paid" {
		t.Errorf("paying a paid invoice: %d %v", c, m)
	}

	// Support: unknown plan, order, one open invoice, settle, extension math.
	if c, m := do("POST", "/api/v1/subscription/support-orders", "admin", "", map[string]any{"support_id": "gold"}); c != 422 {
		t.Errorf("unknown plan: %d %v", c, m)
	}
	code, order := do("POST", "/api/v1/subscription/support-orders", "admin", "", map[string]any{"support_id": "pro"})
	if code != 201 || order["number"] != "MDK-0002" || order["amount"] != float64(2400000) || order["item"] != "Priority Support Pro, 1 year" || order["status"] != "unpaid" {
		t.Fatalf("support order: %d %v", code, order)
	}
	if c, m := do("POST", "/api/v1/subscription/support-orders", "admin", "", map[string]any{"support_id": "priority"}); c != 409 || errCode(m) != "support_invoice_open" {
		t.Errorf("a second support order: %d %v", c, m)
	}
	settle := func(invoiceID string, key string) {
		_, pm := pay(invoiceID, key, "bca_va")
		if c, _ := hook(pm["id"].(string), "settlement", int64(pm["amount"].(float64)), "tx-"+key); c != 200 {
			t.Fatalf("settle %s: %d", key, c)
		}
	}
	settle(order["id"].(string), "s1")
	_, sub = do("GET", "/api/v1/subscription", "admin", "", nil)
	sup := sub["support"].(map[string]any)
	if sup["id"] != "pro" || sup["until"] != "2027-11-29" || sup["active"] != true {
		t.Errorf("bought now: one year from today: %v", sup)
	}
	// Buying early appends to the end date; buying after expiry starts from today.
	_, o2 := do("POST", "/api/v1/subscription/support-orders", "admin", "", map[string]any{"support_id": "priority"})
	settle(o2["id"].(string), "s2")
	_, sub = do("GET", "/api/v1/subscription", "admin", "", nil)
	if sup := sub["support"].(map[string]any); sup["until"] != "2028-11-29" || sup["id"] != "priority" {
		t.Errorf("renewed before expiry: %v", sup)
	}
	exec(`UPDATE subscriptions SET support_until = '2026-01-15' WHERE facility_id = $1`, fac)
	_, o3 := do("POST", "/api/v1/subscription/support-orders", "admin", "", map[string]any{"support_id": "priority"})
	settle(o3["id"].(string), "s3")
	_, sub = do("GET", "/api/v1/subscription", "admin", "", nil)
	if sup := sub["support"].(map[string]any); sup["until"] != "2027-11-29" {
		t.Errorf("renewed after expiry: %v", sup)
	}
	exec(`UPDATE subscriptions SET support_until = '2026-11-28' WHERE facility_id = $1`, fac)
	_, sub = do("GET", "/api/v1/subscription", "admin", "", nil)
	if sub["support"].(map[string]any)["active"] != false {
		t.Errorf("an ended support is not active: %v", sub["support"])
	}

	// An expired payment can still settle when the provider confirms the money arrived.
	_, o4 := do("POST", "/api/v1/subscription/support-orders", "admin", "", map[string]any{"support_id": "priority"})
	_, pm := pay(o4["id"].(string), "s4", "qris")
	exec(`UPDATE invoice_payments SET expires_at = '2026-11-29T03:00:00Z' WHERE id = $1`, pm["id"])
	if _, st := do("GET", "/api/v1/subscription/payments/"+pm["id"].(string), "admin", "", nil); st["status"] != "expired" {
		t.Errorf("a payment past its time reads expired: %v", st["status"])
	}
	hook(pm["id"].(string), "settlement", 1500000, "late")
	if _, st := do("GET", "/api/v1/subscription/invoices/"+o4["id"].(string), "admin", "", nil); st["status"] != "paid" {
		t.Errorf("a late settlement still pays: %v", st)
	}

	// List.
	code, list := do("GET", "/api/v1/subscription/invoices?limit=2", "admin", "", nil)
	if code != 200 || len(list["data"].([]any)) != 2 || list["next_cursor"] == nil {
		t.Fatalf("list: %d %v", code, list)
	}
	if _, pg := do("GET", "/api/v1/subscription/invoices?limit=2&cursor="+list["next_cursor"].(string), "admin", "", nil); len(pg["data"].([]any)) != 2 || pg["next_cursor"] == nil {
		t.Errorf("rest of the list: %v", pg)
	}
	if c, _ := do("GET", "/api/v1/subscription/invoices?status=weird", "admin", "", nil); c != 422 {
		t.Errorf("bad status: %d", c)
	}
	if c, m := do("GET", "/api/v1/subscription/invoices?status=unpaid", "admin", "", nil); c != 200 || len(m["data"].([]any)) != 0 {
		t.Errorf("unpaid: %d %v", c, m)
	}
	for _, a := range []string{"subscription.support_order", "subscription.payment.create"} {
		if one(`SELECT count(*)::text FROM audit_logs WHERE action = $1 AND facility_id = $2`, a, fac) == "0" {
			t.Errorf("audit %s", a)
		}
	}
}
