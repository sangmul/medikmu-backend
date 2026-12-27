package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	reportinghttp "github.com/sangmul/medikmu-backend/internal/reporting/http"
	reportingservice "github.com/sangmul/medikmu-backend/internal/reporting/service"
	reportingstore "github.com/sangmul/medikmu-backend/internal/reporting/store"
)

// TestReportingEndToEnd checks the headers, media type, roles, isolation and the audit trail of the compliance reports.
func TestReportingEndToEnd(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	au := audit.NewPostgres(pool)
	svc := reportingservice.New(reportingstore.New(pool), au)
	principals := map[string]authctx.Principal{}
	verify := func(token string) (authctx.Principal, error) {
		if p, ok := principals[token]; ok {
			return p, nil
		}
		return authctx.Principal{}, fmt.Errorf("unknown token")
	}
	srv := httpx.NewRouter(config.Config{}, reportinghttp.New(svc, verify).Mount)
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
	fac2 := one(`INSERT INTO facilities (name, kind) VALUES ('Lain', 'clinic') RETURNING id::text`)
	n := 0
	person := func(token, f, role string) string {
		n++
		id := one(`INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', $2) RETURNING id::text`, fmt.Sprintf("r%d@x.test", n), "=dr. "+token)
		exec(`INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, $3)`, id, f, role)
		principals[token] = authctx.Principal{UserID: id, FacilityID: f, Role: role}
		return id
	}
	person("admin", fac, "admin")
	doc := person("doctor", fac, "doctor")
	person("nurse", fac, "nurse")
	person("other", fac2, "admin")
	withNIK := one(`INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, nik, consent_at)
		VALUES ($1, 'MRN-1', 'Rendra Wijaya', 'M', '2020-09-14', '0812', 'private', '3174010101200001', now()) RETURNING id::text`, fac)
	exec(`INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, consent_at) VALUES ($1, 'MRN-2', 'Siti Aminah', 'F', '1990-03-01', '0812', 'bpjs', now())`, fac)
	visit := one(`INSERT INTO appointments (facility_id, doctor_user_id, patient_id, starts_at, minutes, status, kind, source)
		VALUES ($1, $2, $3, '2026-11-29T02:00:00Z', 15, 'done', 'inperson', 'staff') RETURNING id::text`, fac, doc, withNIK)
	exec(`INSERT INTO diagnoses (facility_id, patient_id, appointment_id, code, title, kind, since) VALUES ($1, $2, $3, 'J06.9', 'URTI', 'primary', '2026-11-29')`, fac, withNIK, visit)

	do := func(path, token string) (int, string, map[string][]string) {
		req := httptest.NewRequest("GET", path, bytes.NewReader(nil))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String(), rec.Header()
	}
	asJSON := func(body string) map[string]any {
		var m map[string]any
		_ = json.Unmarshal([]byte(body), &m)
		return m
	}
	code, body, _ := do("/api/v1/compliance/satusehat/readiness", "doctor")
	m := asJSON(body)
	if code != 200 || m["total"].(float64) != 2 || m["with_nik"].(float64) != 1 || m["missing_count"].(float64) != 1 || strings.Contains(body, "3174010101200001") {
		t.Fatalf("readiness: %d %s", code, body)
	}
	if code, _, _ := do("/api/v1/compliance/satusehat/readiness", "nurse"); code != 403 {
		t.Fatalf("nurse readiness: %d", code)
	}
	if code, body, _ := do("/api/v1/compliance/satusehat/readiness", "other"); code != 200 || asJSON(body)["total"].(float64) != 0 {
		t.Fatalf("other facility readiness: %d %s", code, body)
	}
	if code, _, _ := do("/api/v1/compliance/satusehat/fhir-bundle?from=2026-11-01&to=2026-11-30", "doctor"); code != 403 {
		t.Fatalf("doctor fhir: %d", code)
	}
	if code, _, _ := do("/api/v1/compliance/satusehat/fhir-bundle?from=2026-11-01", "admin"); code != 422 {
		t.Fatalf("missing to: %d", code)
	}
	code, body, h := do("/api/v1/compliance/satusehat/fhir-bundle?from=2026-11-01&to=2026-11-30", "admin")
	if code != 200 || !strings.HasPrefix(h["Content-Type"][0], "application/fhir+json") || h["Cache-Control"][0] != "no-store" || h["X-Skipped-Patients"][0] != "0" ||
		!strings.Contains(body, `"resourceType":"Condition"`) || !strings.Contains(body, "3174010101200001") || !strings.Contains(body, "2026-11-29T09:00:00+07:00") {
		t.Fatalf("fhir: %d %v %s", code, h, body)
	}
	if code, body, _ := do("/api/v1/compliance/satusehat/fhir-bundle?from=2026-11-01&to=2026-11-30", "other"); code != 200 || strings.Contains(body, "Rendra") {
		t.Fatalf("other facility fhir: %d %s", code, body)
	}
	// The immunization bundle: same role, NIK and no-store rules; a dose of the NIK patient is in, a dose of the one without is skipped.
	exec(`INSERT INTO immunization_doses (facility_id, patient_id, code, given_on, batch_no, expiry, site, vaccinator, consent_id, created_by)
		VALUES ($1, $2, 'dpt1', '2026-11-10', 'B-77', '2027-06-30', 'Left thigh', 'Bidan Sari', gen_random_uuid(), (SELECT id FROM users LIMIT 1))`, fac, withNIK)
	exec(`INSERT INTO immunization_doses (facility_id, patient_id, code, given_on, batch_no, expiry, site, vaccinator, consent_id, created_by)
		SELECT $1, id, 'bcg', '2026-11-11', 'B-78', '2027-06-30', 'Left upper arm', 'Bidan Sari', gen_random_uuid(), (SELECT id FROM users LIMIT 1) FROM patients WHERE mrn = 'MRN-2'`, fac)
	if code, _, _ := do("/api/v1/compliance/satusehat/fhir-immunizations?from=2026-11-01&to=2026-11-30", "doctor"); code != 403 {
		t.Fatalf("doctor fhir immunizations: %d", code)
	}
	code, body, h = do("/api/v1/compliance/satusehat/fhir-immunizations?from=2026-11-01&to=2026-11-30", "admin")
	if code != 200 || !strings.HasPrefix(h["Content-Type"][0], "application/fhir+json") || h["Cache-Control"][0] != "no-store" || h["X-Skipped-Patients"][0] != "1" ||
		!strings.Contains(body, `"resourceType":"Immunization"`) || !strings.Contains(body, `"lotNumber":"B-77"`) || !strings.Contains(body, "3174010101200001") || strings.Contains(body, "Bidan Sari") || strings.Contains(body, "B-78") {
		t.Fatalf("fhir immunizations: %d %v %s", code, h, body)
	}
	if code, body, _ := do("/api/v1/compliance/satusehat/fhir-immunizations?from=2026-11-01&to=2026-11-30", "other"); code != 200 || strings.Contains(body, "Immunization\"") {
		t.Fatalf("other facility fhir immunizations: %d %s", code, body)
	}
	code, body, _ = do("/api/v1/compliance/reports/visits?month=2026-11", "doctor")
	m = asJSON(body)
	if code != 200 || m["total"].(float64) != 1 || m["rows"].([]any)[0].(map[string]any)["payer"] != "Private" {
		t.Fatalf("visits: %d %s", code, body)
	}
	code, body, h = do("/api/v1/compliance/reports/visits?month=2026-11&format=csv", "admin")
	if code != 200 || !strings.HasPrefix(body, "Month,Doctor,Payer,Visits\n") || !strings.Contains(body, "'=dr. doctor") || !strings.Contains(body, "2026-11,Total,,1") || !strings.HasPrefix(h["Content-Type"][0], "text/csv") {
		t.Fatalf("visits csv: %d %q", code, body)
	}
	if code, _, _ := do("/api/v1/compliance/reports/visits?month=2026-13", "admin"); code != 422 {
		t.Fatalf("bad month: %d", code)
	}
	if code, _, _ := do("/api/v1/compliance/reports/visits?month=2026-11", "nurse"); code != 403 {
		t.Fatalf("nurse visits: %d", code)
	}
	if code, body, _ := do("/api/v1/compliance/reports/evidence", "admin"); code != 200 || asJSON(body)["rme"].(map[string]any)["patients"].(float64) != 2 {
		t.Fatalf("evidence: %d %s", code, body)
	}
	if code, _, _ := do("/api/v1/compliance/reports/evidence", "doctor"); code != 403 {
		t.Fatalf("doctor evidence: %d", code)
	}
	for _, action := range []string{"satusehat.readiness.read", "satusehat.export", "report.visits.read", "report.evidence.read"} {
		if c := one(`SELECT count(*)::text FROM audit_logs WHERE action = $1 AND facility_id = $2`, action, fac); c == "0" {
			t.Errorf("no audit row for %s", action)
		}
	}
	if c := one(`SELECT count(*)::text FROM audit_logs WHERE metadata::text LIKE '%3174010101200001%' OR metadata::text LIKE '%Rendra%' OR metadata::text LIKE '%Siti%'`); c != "0" {
		t.Errorf("a NIK or a name leaked into the audit log")
	}
}
