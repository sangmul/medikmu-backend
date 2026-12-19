package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	compliancehttp "github.com/sangmul/medikmu-backend/internal/compliance/http"
	complianceservice "github.com/sangmul/medikmu-backend/internal/compliance/service"
	compliancestore "github.com/sangmul/medikmu-backend/internal/compliance/store"
	facilitiesservice "github.com/sangmul/medikmu-backend/internal/facilities/service"
	facilitiesstore "github.com/sangmul/medikmu-backend/internal/facilities/store"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	settingsservice "github.com/sangmul/medikmu-backend/internal/settings/service"
	settingsstore "github.com/sangmul/medikmu-backend/internal/settings/store"
)

// TestComplianceEndToEnd runs the real adapters: permits are the practitioner credentials, a hospital is refused the clinic
// pages, another facility's people and papers never show up.
func TestComplianceEndToEnd(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	au := audit.NewPostgres(pool)
	settingsSvc := settingsservice.New(settingsstore.New(pool), au)
	facSvc := facilitiesservice.New(facilitiesstore.New(pool), au)
	now := time.Date(2026, 12, 19, 3, 0, 0, 0, time.UTC)
	svc := complianceservice.New(compliancestore.New(pool), complianceFacilities{facSvc}, complianceTeam{facSvc}, complianceCredentials{settingsSvc}, au,
		complianceservice.WithClock(func() time.Time { return now }))
	principals := map[string]authctx.Principal{}
	verify := func(token string) (authctx.Principal, error) {
		if p, ok := principals[token]; ok {
			return p, nil
		}
		return authctx.Principal{}, fmt.Errorf("unknown token")
	}
	srv := httpx.NewRouter(config.Config{}, compliancehttp.New(svc, verify).Mount)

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
	fac := one(`INSERT INTO facilities (name, kind) VALUES ('Klinik', 'clinic') RETURNING id::text`)
	fac2 := one(`INSERT INTO facilities (name, kind) VALUES ('Klinik Lain', 'clinic') RETURNING id::text`)
	hosp := one(`INSERT INTO facilities (name, kind) VALUES ('RS', 'hospital') RETURNING id::text`)
	n := 0
	person := func(token, f, role string) string {
		n++
		id := one(`INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', $2) RETURNING id::text`, fmt.Sprintf("c%d@x.test", n), "Nama "+token)
		exec(`INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, $3)`, id, f, role)
		principals[token] = authctx.Principal{UserID: id, FacilityID: f, Role: role}
		return id
	}
	person("admin", fac, "admin")
	person("finance", fac, "finance")
	person("nurse", fac, "nurse")
	doc := person("doctor", fac, "doctor")
	person("staff", fac, "staff")
	foreign := person("other-doc", fac2, "doctor")
	person("hosp-admin", hosp, "admin")
	exec(`INSERT INTO practitioner_credentials (user_id, str_number, str_expiry, sip_number, sip_expiry, licence_verified_at) VALUES ($1, 'STR-1', '2029-01-01', 'SIP-1', '2027-02-01', now())`, doc)
	exec(`INSERT INTO practitioner_profiles (user_id, specialty, title, bio) VALUES ($1, 'pediatrics', 'Sp.A', 'bio')`, doc)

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

	code, m := do("GET", "/api/v1/compliance/permits", "finance", nil)
	if code != 200 || len(m["data"].([]any)) != 2 || m["alert_count"].(float64) != 1 {
		t.Fatalf("permits: %d %v", code, m)
	}
	for _, p := range m["data"].([]any) {
		if p.(map[string]any)["user_id"] == foreign {
			t.Fatal("another facility's doctor is listed")
		}
	}
	if code, _ := do("PUT", "/api/v1/compliance/permits/"+foreign, "admin", map[string]any{"str": "X"}); code != 404 {
		t.Fatalf("foreign member must be 404, got %d", code)
	}
	if code, _ := do("PUT", "/api/v1/compliance/permits/"+doc, "finance", map[string]any{"str": "X"}); code != 403 {
		t.Fatalf("finance write: %d", code)
	}
	if code, m := do("PUT", "/api/v1/compliance/permits/"+doc, "admin", map[string]any{"stra": "X"}); code != 422 {
		t.Fatalf("stra for a doctor: %d %v", code, m)
	}
	if code, m := do("PUT", "/api/v1/compliance/permits/"+doc, "admin", map[string]any{"sip_end": "2027-03-01"}); code != 200 {
		t.Fatalf("sip_end: %d %v", code, m)
	}
	// Changing a number clears the verification and keeps the profile (specialty) intact.
	if code, m := do("PUT", "/api/v1/compliance/permits/"+doc, "admin", map[string]any{"str": "STR-2", "str_end": nil}); code != 200 {
		t.Fatalf("str: %d %v", code, m)
	}
	if v := one(`SELECT COALESCE(licence_verified_at::text, 'cleared') FROM practitioner_credentials WHERE user_id = $1`, doc); v != "cleared" {
		t.Fatalf("verification not cleared: %s", v)
	}
	if s := one(`SELECT specialty FROM practitioner_profiles WHERE user_id = $1`, doc); s != "pediatrics" {
		t.Fatalf("profile clobbered: %s", s)
	}
	if a := one(`SELECT count(*)::text FROM audit_logs WHERE action = 'compliance.permit.save' AND facility_id = $1`, fac); a != "2" {
		t.Fatalf("audit rows: %s", a)
	}

	// Profile and papers.
	if code, _ := do("PUT", "/api/v1/compliance/profile", "admin", map[string]any{"inpatient": true, "beds": 0, "surgery": "none"}); code != 422 {
		t.Fatalf("inpatient without beds: %d", code)
	}
	if code, m := do("PUT", "/api/v1/compliance/profile", "admin", map[string]any{"inpatient": true, "beds": 6, "surgery": "minor", "confirmed": map[string]bool{"sop": true}}); code != 200 || m["beds"].(float64) != 6 {
		t.Fatalf("profile: %d %v", code, m)
	}
	if code, m := do("GET", "/api/v1/compliance/profile", "doctor", nil); code != 200 || m["surgery"] != "minor" {
		t.Fatalf("doctor read: %d %v", code, m)
	}
	if code, m := do("GET", "/api/v1/compliance/profile", "hosp-admin", nil); code != 404 {
		t.Fatalf("hospital: %d %v", code, m)
	}
	if code, m := do("GET", "/api/v1/compliance/profile", "other-doc", nil); code != 200 || m["beds"].(float64) != 0 {
		t.Fatalf("other clinic sees defaults, not ours: %d %v", code, m)
	}
	if code, m := do("PUT", "/api/v1/compliance/docs/puskesmas", "admin", map[string]any{"reference": "Surat 1", "date": "2025-11-02", "until": "2026-12-20"}); code != 200 || m["state"] != "expiring" {
		t.Fatalf("doc: %d %v", code, m)
	}
	code, m = do("GET", "/api/v1/compliance/docs", "finance", nil)
	if code != 200 || len(m["data"].([]any)) != 5 || len(m["alerts"].([]any)) != 1 {
		t.Fatalf("docs: %d %v", code, m)
	}
	if code, m := do("GET", "/api/v1/compliance/docs", "other-doc", nil); code != 200 || len(m["alerts"].([]any)) != 0 {
		t.Fatalf("other clinic's alerts: %d %v", code, m)
	}
	if code, _ := do("PUT", "/api/v1/compliance/docs/bogus", "admin", map[string]any{"reference": "x"}); code != 404 {
		t.Fatalf("unknown kind: %d", code)
	}
	if code, m := do("GET", "/api/v1/compliance/summary", "admin", nil); code != 200 || m["doc_alerts"].(float64) != 1 || m["permit_alerts"].(float64) != 0 {
		t.Fatalf("summary: %d %v", code, m)
	}
}
