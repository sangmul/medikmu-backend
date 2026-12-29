package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	familydomain "github.com/sangmul/medikmu-backend/internal/family/domain"
	familyhttp "github.com/sangmul/medikmu-backend/internal/family/http"
	familyservice "github.com/sangmul/medikmu-backend/internal/family/service"
	familystore "github.com/sangmul/medikmu-backend/internal/family/store"
	medicineshttp "github.com/sangmul/medikmu-backend/internal/medicines/http"
	medicinesservice "github.com/sangmul/medikmu-backend/internal/medicines/service"
	medicinesstore "github.com/sangmul/medikmu-backend/internal/medicines/store"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

type fakeBPJS struct {
	mu     sync.Mutex
	calls  int
	active bool
	fail   bool
}

func (f *fakeBPJS) Check(_ context.Context, number string) (familydomain.BPJSResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.fail {
		return familydomain.BPJSResult{}, errors.New("timeout")
	}
	if f.active {
		return familydomain.BPJSResult{Active: true, Text: "Aktif"}, nil
	}
	return familydomain.BPJSResult{Active: false, Text: "Tidak aktif"}, nil
}

func TestMedicinesCatalogAndBPJS(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	fake := &fakeBPJS{active: true}
	fstore := familystore.New(pool)
	withClient := familyservice.New(fstore, familyservice.WithBPJS(fake, fstore), familyservice.WithClock(func() time.Time { return now }))
	noClient := familyservice.New(fstore, familyservice.WithBPJS(nil, fstore), familyservice.WithClock(func() time.Time { return now }))
	principals := map[string]authctx.Principal{}
	verify := func(token string) (authctx.Principal, error) {
		if p, ok := principals[token]; ok {
			return p, nil
		}
		return authctx.Principal{}, fmt.Errorf("unknown token")
	}
	build := func(fs *familyservice.Service) http.Handler {
		return httpx.NewRouter(config.Config{},
			familyhttp.New(fs, verify, familyhttp.WithBPJSLimiter(httpx.NewHourlyLimiter(3))).Mount,
			medicineshttp.New(medicinesservice.New(medicinesstore.New(pool)), verify, medicineshttp.WithLimiter(httpx.NewLimiter(6000, 1000))).Mount)
	}
	srv, srvNoClient := build(withClient), build(noClient)

	one := func(q string, args ...any) string {
		var s string
		if err := pool.QueryRow(ctx, q, args...).Scan(&s); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return s
	}
	n := 0
	account := func(token string) string {
		n++
		id := one(`INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', 'Ibu Uji') RETURNING id::text`, fmt.Sprintf("p%d@x.test", n))
		principals[token] = authctx.Principal{UserID: id}
		return id
	}
	userA, userB := account("a"), account("b")
	memWith := one(`INSERT INTO family_members (user_id, full_name, relation, sex, birth_date, bpjs_number, bpjs_holder_name, bpjs_class)
		VALUES ($1, 'Dewi Anggraini', 'self', 'F', '1990-01-02', '0001234567890', 'Dewi Anggraini', 2) RETURNING id::text`, userA)
	memWithout := one(`INSERT INTO family_members (user_id, full_name, relation, sex, birth_date) VALUES ($1, 'Salsabila', 'child', 'F', '2024-07-14') RETURNING id::text`, userA)
	_ = userB

	do := func(h http.Handler, method, path, token string, body any) (int, map[string]any, http.Header) {
		var rd *bytes.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			rd = bytes.NewReader(raw)
		} else {
			rd = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, rd)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var m map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &m)
		return rec.Code, m, rec.Header()
	}
	errCode := func(m map[string]any) string {
		e, _ := m["error"].(map[string]any)
		c, _ := e["code"].(string)
		return c
	}

	// --- medicines ---
	if code, _, _ := do(srv, "GET", "/api/v1/medicines", "", nil); code != 401 {
		t.Errorf("no session: %d", code)
	}
	if code, m, _ := do(srv, "GET", "/api/v1/medicines?q=p", "a", nil); code != 422 || errCode(m) != "validation_failed" {
		t.Errorf("short q: %d %v", code, m)
	}
	if code, _, _ := do(srv, "GET", "/api/v1/medicines?form=potion", "a", nil); code != 422 {
		t.Errorf("bad form: %d", code)
	}
	code, list, hdr := do(srv, "GET", "/api/v1/medicines?q=paracetamol", "a", nil)
	items, _ := list["data"].([]any)
	if code != 200 || len(items) == 0 || hdr.Get("Cache-Control") != "private, max-age=3600" {
		t.Fatalf("search: %d %v %v", code, list, hdr)
	}
	first := items[0].(map[string]any)
	if first["id"] == nil || first["source"] != "Formularium Medikmu" || first["indications"] != nil || len(first["warnings"].([]any)) != 0 || first["prescription_only"] != nil {
		t.Errorf("an item carries the catalog's data and no unreviewed clinical text: %v", first)
	}
	for _, k := range []string{"default_dose", "default_frequency", "penicillin", "min_age_years", "default_instructions"} {
		if _, ok := first[k]; ok {
			t.Errorf("prescribing field %s leaks into the patient catalog", k)
		}
	}
	// Paging by cursor covers the whole catalog once, in name order.
	seen, path := map[string]bool{}, "/api/v1/medicines?limit=3"
	for pages := 0; pages < 100; pages++ {
		code, pg, _ := do(srv, "GET", path, "a", nil)
		if code != 200 {
			t.Fatalf("page: %d %v", code, pg)
		}
		for _, it := range pg["data"].([]any) {
			id := it.(map[string]any)["id"].(string)
			if seen[id] {
				t.Fatalf("%s twice", id)
			}
			seen[id] = true
		}
		next, _ := pg["next_cursor"].(string)
		if next == "" {
			break
		}
		path = "/api/v1/medicines?limit=3&cursor=" + next
	}
	if total := one(`SELECT count(*)::text FROM medicines`); fmt.Sprint(len(seen)) != total {
		t.Errorf("paged %d of %s", len(seen), total)
	}
	if code, _, _ := do(srv, "GET", "/api/v1/medicines?cursor=zzz", "a", nil); code != 422 {
		t.Errorf("bad cursor: %d", code)
	}
	if code, _, _ := do(srv, "GET", "/api/v1/medicines?q="+strings.Repeat("x", 81), "a", nil); code != 422 {
		t.Errorf("long q: %d", code)
	}
	id := first["id"].(string)
	code, one1, _ := do(srv, "GET", "/api/v1/medicines/"+id, "a", nil)
	if code != 200 || one1["id"] != id || one1["side_effects"] == nil || one1["interactions"] == nil {
		t.Errorf("detail: %d %v", code, one1)
	}
	if code, m, _ := do(srv, "GET", "/api/v1/medicines/NOPE", "a", nil); code != 404 || errCode(m) != "medicine_not_found" {
		t.Errorf("unknown: %d %v", code, m)
	}

	// --- BPJS ---
	path1, check := "/api/v1/family-members/"+memWith+"/bpjs", "/api/v1/family-members/"+memWith+"/bpjs/check"
	if code, m, _ := do(srv, "GET", "/api/v1/family-members/"+memWithout+"/bpjs", "a", nil); code != 404 || errCode(m) != "bpjs_not_set" {
		t.Errorf("no card: %d %v", code, m)
	}
	for _, p := range []string{path1, check} {
		method := "GET"
		if p == check {
			method = "POST"
		}
		if code, m, _ := do(srv, method, p, "b", nil); code != 404 {
			t.Errorf("another account's member %s: %d %v", p, code, m)
		}
	}
	// Without an integration: the card with an unknown status, and a forced check is a 502.
	code, c, hdr := do(srvNoClient, "GET", path1, "a", nil)
	if code != 200 || c["number"] != "0001234567890" || c["service_class"] != float64(2) || c["active"] != nil || c["status_text"] != nil || c["checked_at"] != nil || hdr.Get("Cache-Control") != "no-store" {
		t.Errorf("no integration: %d %v %v", code, c, hdr)
	}
	if code, m, _ := do(srvNoClient, "POST", check, "a", nil); code != 502 || errCode(m) != "bpjs_unavailable" {
		t.Errorf("check without integration: %d %v", code, m)
	}
	// With one: the first read asks, the second within 24 h reuses the answer.
	code, c, _ = do(srv, "GET", path1, "a", nil)
	if code != 200 || c["active"] != true || c["status_text"] != "Aktif" || c["checked_at"] != "2026-11-29T09:00:00Z" || c["source"] != "bpjs_vclaim" {
		t.Fatalf("first read: %d %v", code, c)
	}
	do(srv, "GET", path1, "a", nil)
	if fake.calls != 1 {
		t.Errorf("cached for 24 h: %d calls", fake.calls)
	}
	// The family endpoints show the cached status inline.
	_, mem, _ := do(srv, "GET", "/api/v1/family-members/"+memWith, "a", nil)
	if b, _ := mem["bpjs"].(map[string]any); b["active"] != true || b["checked_at"] != "2026-11-29T09:00:00Z" {
		t.Errorf("inline status: %v", mem["bpjs"])
	}
	_, all, _ := do(srv, "GET", "/api/v1/family-members", "a", nil)
	for _, it := range all["data"].([]any) {
		m := it.(map[string]any)
		if m["id"] == memWith && m["bpjs"].(map[string]any)["active"] != true {
			t.Errorf("list status: %v", m)
		}
	}
	// A day later the status is asked again; if the integration is down the stale answer stays and the screen does not fail.
	now = now.Add(25 * time.Hour)
	fake.fail = true
	if code, c, _ := do(srv, "GET", path1, "a", nil); code != 200 || c["active"] != true || c["checked_at"] != "2026-11-29T09:00:00Z" {
		t.Errorf("stale while down: %d %v", code, c)
	}
	fake.fail = false
	fake.active = false
	if code, c, _ := do(srv, "POST", check, "a", nil); code != 200 || c["active"] != false || c["status_text"] != "Tidak aktif" {
		t.Errorf("forced check: %d %v", code, c)
	}
	fake.fail = true
	if code, m, _ := do(srv, "POST", check, "a", nil); code != 502 || errCode(m) != "bpjs_unavailable" {
		t.Errorf("check while down: %d %v", code, m)
	}
	// Three forced checks an hour per member (this was the second): the third still runs, the fourth is refused.
	if code, _, _ := do(srv, "POST", check, "a", nil); code != 502 {
		t.Errorf("third check: %d", code)
	}
	if code, m, _ := do(srv, "POST", check, "a", nil); code != 429 || errCode(m) != "rate_limited" {
		t.Errorf("fourth check: %d %v", code, m)
	}
	// Changing the card makes the cached answer stale: the new number has no status until it is checked.
	if _, err := pool.Exec(ctx, `UPDATE family_members SET bpjs_number = '0009876543210' WHERE id = $1`, memWith); err != nil {
		t.Fatal(err)
	}
	if code, c, _ := do(srvNoClient, "GET", path1, "a", nil); code != 200 || c["number"] != "0009876543210" || c["active"] != nil {
		t.Errorf("a changed card has no status: %d %v", code, c)
	}
	// The card number never reaches the cache table.
	if one(`SELECT count(*)::text FROM bpjs_status WHERE number_hash = convert_to('0009876543210', 'UTF8')`) != "0" {
		t.Error("the number is stored as a hash only")
	}
}
