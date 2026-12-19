package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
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
	qualityhttp "github.com/sangmul/medikmu-backend/internal/quality/http"
	qualityservice "github.com/sangmul/medikmu-backend/internal/quality/service"
	qualitystore "github.com/sangmul/medikmu-backend/internal/quality/store"
	settingsservice "github.com/sangmul/medikmu-backend/internal/settings/service"
	settingsstore "github.com/sangmul/medikmu-backend/internal/settings/store"
)

// TestQualityEndToEnd runs the real patients adapter and the compliance summary on top of the quality data.
func TestQualityEndToEnd(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	au := audit.NewPostgres(pool)
	stack := newClinicalStack(pool, au, nil)
	now := time.Date(2026, 11, 29, 1, 10, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	qsvc := qualityservice.New(qualitystore.New(pool), qualityPatients{stack.patients}, au, qualityservice.WithClock(clock))
	facSvc := facilitiesservice.New(facilitiesstore.New(pool), au)
	settingsSvc := settingsservice.New(settingsstore.New(pool), au)
	csvc := complianceservice.New(compliancestore.New(pool), complianceFacilities{facSvc}, complianceTeam{facSvc}, complianceCredentials{settingsSvc}, au,
		complianceservice.WithClock(clock), complianceservice.WithIncidents(qsvc))
	principals := map[string]authctx.Principal{}
	verify := func(token string) (authctx.Principal, error) {
		if p, ok := principals[token]; ok {
			return p, nil
		}
		return authctx.Principal{}, fmt.Errorf("unknown token")
	}
	srv := httpx.NewRouter(config.Config{}, qualityhttp.New(qsvc, verify).Mount, compliancehttp.New(csvc, verify).Mount)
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
		id := one(`INSERT INTO users (email, password_hash, full_name) VALUES ($1, 'x', $2) RETURNING id::text`, fmt.Sprintf("q%d@x.test", n), "Ns. "+token)
		if _, err := pool.Exec(ctx, `INSERT INTO memberships (user_id, facility_id, role) VALUES ($1, $2, $3)`, id, f, role); err != nil {
			t.Fatal(err)
		}
		principals[token] = authctx.Principal{UserID: id, FacilityID: f, Role: role}
	}
	person("admin", fac, "admin")
	person("doctor", fac, "doctor")
	person("nurse", fac, "nurse")
	person("staff", fac, "staff")
	person("other", fac2, "admin")
	pat := one(`INSERT INTO patients (facility_id, mrn, full_name, sex, birth_date, phone, payment_type, consent_at)
		VALUES ($1, 'MRN-1', 'Rendra Wijaya', 'M', '2020-09-14', '081200000001', 'private', now()) RETURNING id::text`, fac)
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
	report := map[string]any{"date": "2026-11-20", "time": "14:30", "type": "KNC", "category": "Medication", "grade": "blue", "location": "=Room 2", "patient_id": pat,
		"description": "Wrong strength of syrup prepared, noticed before hand-over.", "immediate_action": "Discarded."}
	if code, _, _ := do("POST", "/api/v1/incidents", "other", report); code != 404 {
		t.Fatalf("other facility's patient: %d", code)
	}
	code, m, _ := do("POST", "/api/v1/incidents", "staff", report)
	if code != 201 || m["number"] != "INS-2026-0001" || m["due_date"] != "2026-11-27" || m["overdue"] != true || m["review_kind"] != "Simple review" {
		t.Fatalf("report: %d %v", code, m)
	}
	id := m["id"].(string)
	// Patient identity: admin and doctor only.
	if _, m, _ := do("GET", "/api/v1/incidents", "nurse", nil); m["data"].([]any)[0].(map[string]any)["patient_id"] != nil {
		t.Fatalf("a nurse must not see the patient: %v", m)
	}
	if _, m, _ := do("GET", "/api/v1/incidents", "doctor", nil); m["data"].([]any)[0].(map[string]any)["patient_id"] != pat {
		t.Fatalf("a doctor sees the patient: %v", m)
	}
	if code, _, _ := do("GET", "/api/v1/incidents?format=csv", "nurse", nil); code != 403 {
		t.Fatalf("nurse csv: %d", code)
	}
	code, _, body := do("GET", "/api/v1/incidents?format=csv", "doctor", nil)
	if code != 200 || !strings.Contains(body, "Rendra Wijaya") || !strings.Contains(body, "'=Room 2") || !strings.HasPrefix(body, "Number,Date,Time,Type") {
		t.Fatalf("csv: %d %q", code, body)
	}
	if code, m, _ := do("GET", "/api/v1/incidents", "other", nil); code != 200 || len(m["data"].([]any)) != 0 {
		t.Fatalf("other facility list: %d %v", code, m)
	}
	if code, _, _ := do("POST", "/api/v1/incidents/"+id+"/start-review", "nurse", map[string]any{}); code != 403 {
		t.Fatalf("nurse start review: %d", code)
	}
	if code, _, _ := do("POST", "/api/v1/incidents/"+id+"/close", "doctor", map[string]any{"root_cause": "Two shelves", "corrective_action": "Colour labels"}); code != 409 {
		t.Fatalf("close before review: %d", code)
	}
	if code, m, _ := do("POST", "/api/v1/incidents/"+id+"/start-review", "other", map[string]any{}); code != 404 {
		t.Fatalf("other facility start: %d %v", code, m)
	}
	if code, m, _ := do("POST", "/api/v1/incidents/"+id+"/start-review", "doctor", map[string]any{}); code != 200 || m["status"] != "investigating" || m["investigation"] == nil {
		t.Fatalf("start: %d %v", code, m)
	}
	if code, _, _ := do("POST", "/api/v1/incidents/"+id+"/start-review", "doctor", map[string]any{}); code != 409 {
		t.Fatalf("second start: %d", code)
	}
	// While one report is open and overdue the compliance summary says so; waste adds its own counter.
	if code, m, _ := do("POST", "/api/v1/waste-entries", "staff", map[string]any{"date": "2026-11-25", "category": "infectious", "kg": 3.5, "stored_at": "Locked bin"}); code != 201 || m["storage"].(map[string]any)["overdue"] != true {
		t.Fatalf("waste: %d %v", code, m)
	}
	if code, m, _ := do("GET", "/api/v1/compliance/summary", "admin", nil); code != 200 || m["open_incidents"].(float64) != 1 || m["overdue_incidents"].(float64) != 1 || m["waste_overdue"].(float64) != 1 {
		t.Fatalf("summary: %d %v", code, m)
	}
	if code, m, _ := do("POST", "/api/v1/incidents/"+id+"/close", "admin", map[string]any{"root_cause": "Two shelves unlabeled", "corrective_action": "Colour labels"}); code != 200 || m["status"] != "closed" || m["closure"] == nil {
		t.Fatalf("close: %d %v", code, m)
	}
	if code, _, _ := do("POST", "/api/v1/incidents/"+id+"/close", "admin", map[string]any{"root_cause": "Two shelves unlabeled", "corrective_action": "Colour labels"}); code != 409 {
		t.Fatalf("second close: %d", code)
	}
	// Hand hygiene and waste roles.
	hh := map[string]any{"date": "2026-11-27", "unit": "Consulting room", "observer": "Ns. Dewi", "observed": 20, "compliant": 17}
	if code, m, _ := do("POST", "/api/v1/hand-hygiene-audits", "staff", hh); code != 201 || m["rate"].(float64) != 85 {
		t.Fatalf("hh: %d %v", code, m)
	}
	if code, _, _ := do("GET", "/api/v1/hand-hygiene-audits", "nurse", nil); code != 403 {
		t.Fatalf("nurse reads hh: %d", code)
	}
	if code, m, _ := do("GET", "/api/v1/hand-hygiene-audits?month=2026-11", "doctor", nil); code != 200 || m["target"].(float64) != 85 || m["month_rate"].(map[string]any)["rate"].(float64) != 85 {
		t.Fatalf("hh list: %d %v", code, m)
	}
	if code, _, _ := do("GET", "/api/v1/waste-entries", "staff", nil); code != 403 {
		t.Fatalf("staff reads waste: %d", code)
	}
	code, m, _ = do("GET", "/api/v1/waste-entries?status=overdue", "nurse", nil)
	if code != 200 || len(m["data"].([]any)) != 1 || m["stored_kg"].(float64) != 3.5 || m["overdue_count"].(float64) != 1 {
		t.Fatalf("waste list: %d %v", code, m)
	}
	wid := m["data"].([]any)[0].(map[string]any)["id"].(string)
	if code, m, _ := do("POST", "/api/v1/waste-entries/"+wid+"/handover", "nurse", map[string]any{"date": "2026-11-29", "transporter": "PT Jasa Medivest", "manifest": "MNF-1"}); code != 200 || m["storage"] != nil || m["handover"] == nil {
		t.Fatalf("handover: %d %v", code, m)
	}
	if code, _, _ := do("POST", "/api/v1/waste-entries/"+wid+"/handover", "nurse", map[string]any{"date": "2026-11-29", "transporter": "T", "manifest": "M"}); code != 409 {
		t.Fatalf("second handover: %d", code)
	}
	for _, action := range []string{"incident.create", "incident.read", "incident.export", "incident.review.start", "incident.close", "hh.audit.create", "waste.create", "waste.handover"} {
		if c := one(`SELECT count(*)::text FROM audit_logs WHERE action = $1 AND facility_id = $2`, action, fac); c == "0" {
			t.Errorf("no audit row for %s", action)
		}
	}
	if c := one(`SELECT count(*)::text FROM audit_logs WHERE metadata::text LIKE '%syrup%' OR metadata::text LIKE '%Rendra%'`); c != "0" {
		t.Errorf("incident text or a patient name leaked into the audit log")
	}
}
