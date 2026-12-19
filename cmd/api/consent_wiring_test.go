package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"testing"

	consenthttp "github.com/sangmul/medikmu-backend/internal/consent/http"
	consentservice "github.com/sangmul/medikmu-backend/internal/consent/service"
	consentstore "github.com/sangmul/medikmu-backend/internal/consent/store"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// TestConsentEndToEnd runs the real patients adapter: another facility's patient is 404, the audit trail is written and the
// consent rows cannot be rewritten through the API.
func TestConsentEndToEnd(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	au := audit.NewPostgres(pool)
	stack := newClinicalStack(pool, au, nil)
	svc := consentservice.New(consentstore.New(pool), consentPatients{stack.patients}, au)
	principals := map[string]authctx.Principal{}
	verify := func(token string) (authctx.Principal, error) {
		if p, ok := principals[token]; ok {
			return p, nil
		}
		return authctx.Principal{}, fmt.Errorf("unknown token")
	}
	srv := httpx.NewRouter(config.Config{}, consenthttp.New(svc, verify).Mount)
	one := func(q string, args ...any) string {
		var s string
		if err := pool.QueryRow(ctx, q, args...).Scan(&s); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return s
	}
	fac := one(`INSERT INTO facilities (name, kind) VALUES ('Klinik', 'clinic') RETURNING id::text`)
	fac2 := one(`INSERT INTO facilities (name, kind) VALUES ('Lain', 'clinic') RETURNING id::text`)
	n := 0
	person := func(token, f, role string) {
		n++
		id := one(`INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', $2) RETURNING id::text`, fmt.Sprintf("k%d@x.test", n), "Ns. "+token)
		if _, err := pool.Exec(ctx, `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, $3)`, id, f, role); err != nil {
			t.Fatal(err)
		}
		principals[token] = authctx.Principal{UserID: id, FacilityID: f, Role: role}
	}
	person("nurse", fac, "nurse")
	person("pharmacist", fac, "pharmacist")
	person("other", fac2, "nurse")
	pat := one(`INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, consent_at)
		VALUES ($1, 'MRN-1', 'Rendra Wijaya', 'M', '2020-09-14', '081200000001', 'private', now()) RETURNING id::text`, fac)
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
	body := map[string]any{"type": "procedure", "scope": "Wound debridement", "given_by": "Ibu Ratna", "relation": "Parent", "signature": "Ratna Kusuma", "witness": "Ns. Dewi"}
	if code, m := do("POST", "/api/v1/patients/"+pat+"/consents", "other", body); code != 404 {
		t.Fatalf("other facility's patient: %d %v", code, m)
	}
	if code, _ := do("POST", "/api/v1/patients/"+pat+"/consents", "pharmacist", body); code != 403 {
		t.Fatalf("pharmacist give: %d", code)
	}
	code, m := do("POST", "/api/v1/patients/"+pat+"/consents", "nurse", body)
	if code != 201 || m["active"] != true || m["withdrawn"] != nil || m["statement"] == "" {
		t.Fatalf("give: %d %v", code, m)
	}
	id := m["id"].(string)
	if code, m := do("GET", "/api/v1/patients/"+pat+"/consents/check?type=procedure", "pharmacist", nil); code != 200 && code != 403 {
		t.Fatalf("check: %d %v", code, m)
	}
	if code, m := do("GET", "/api/v1/patients/"+pat+"/consents/check?type=procedure", "nurse", nil); code != 200 || m["active"] != true || m["consent_id"] != id {
		t.Fatalf("check: %d %v", code, m)
	}
	if code, m := do("GET", "/api/v1/patients/"+pat+"/consents", "nurse", nil); code != 200 || m["active_by_type"].(map[string]any)["procedure"] != id || len(m["data"].([]any)) != 1 {
		t.Fatalf("patient list: %d %v", code, m)
	}
	if code, m := do("GET", "/api/v1/consents?q=rendra&status=active", "nurse", nil); code != 200 || len(m["data"].([]any)) != 1 || m["data"].([]any)[0].(map[string]any)["patient_name"] != "Rendra Wijaya" {
		t.Fatalf("register: %d %v", code, m)
	}
	if code, m := do("GET", "/api/v1/consents", "other", nil); code != 200 || len(m["data"].([]any)) != 0 {
		t.Fatalf("other facility register: %d %v", code, m)
	}
	if code, _ := do("POST", "/api/v1/consents/"+id+"/withdraw", "other", map[string]any{"reason": "not yours"}); code != 404 {
		t.Fatalf("other facility withdraw: %d", code)
	}
	if code, m := do("POST", "/api/v1/consents/"+id+"/withdraw", "nurse", map[string]any{"reason": "Parent changed their mind"}); code != 200 || m["active"] != false || m["withdrawn"] == nil {
		t.Fatalf("withdraw: %d %v", code, m)
	}
	if code, m := do("POST", "/api/v1/consents/"+id+"/withdraw", "nurse", map[string]any{"reason": "Parent changed their mind"}); code != 409 {
		t.Fatalf("second withdraw: %d %v", code, m)
	}
	for _, action := range []string{"consent.create", "consent.read", "consent.withdraw", "consent.check"} {
		if c := one(`SELECT count(*)::text FROM audit_logs WHERE action = $1 AND facility_id = $2`, action, fac); c == "0" {
			t.Errorf("no audit row for %s", action)
		}
	}
}
