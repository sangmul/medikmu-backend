package auditloghttp_test

import (
	"encoding/csv"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/auditlog/auditlogtest"
	"github.com/sangmul/medikmu-backend/internal/auditlog/domain"
	auditloghttp "github.com/sangmul/medikmu-backend/internal/auditlog/http"
	"github.com/sangmul/medikmu-backend/internal/auditlog/service"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

const fac = "b0000000-0000-4000-8000-000000000001"

type env struct {
	srv   http.Handler
	store *auditlogtest.Fake
	rec   *audit.Memory
}

func newEnv(t *testing.T, opts ...auditloghttp.Option) *env {
	t.Helper()
	e := &env{store: &auditlogtest.Fake{}, rec: &audit.Memory{}}
	verify := func(tok string) (authctx.Principal, error) {
		switch tok {
		case "admin", "doctor", "staff":
			return authctx.Principal{UserID: "a0000000-0000-4000-8000-000000000001", FacilityID: fac, Role: tok}, nil
		case "patient":
			return authctx.Principal{UserID: "a0000000-0000-4000-8000-000000000002"}, nil
		}
		return authctx.Principal{}, errors.New("bad token")
	}
	h := auditloghttp.New(service.New(e.store, e.rec), verify, opts...)
	e.srv = httpx.NewRouter(config.Config{}, h.Mount)
	return e
}

func (e *env) do(method, path, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	return rec
}

func code(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var b struct{ Error struct{ Code string } }
	_ = json.Unmarshal(rec.Body.Bytes(), &b)
	return b.Error.Code
}

func sample() domain.Entry {
	return domain.Entry{ID: "3d7e1f0a-5b2c-4c8d-9e6f-1a2b3c4d5e6f", At: time.Date(2026, 11, 29, 8, 2, 11, 0, time.UTC),
		Actor:  domain.Actor{UserID: "9a1b2c3d-4e5f-4a6b-8c7d-0e1f2a3b4c5d", Name: "Budi Hartono", Role: "staff"},
		Action: "bill.payment.create", ResourceType: "bill", ResourceID: "c2f4a6b8-1d3e-4f50-8a7b-9c0d1e2f3a4b",
		PatientID: "a7b8c9d0-e1f2-4a3b-8c4d-5e6f7a8b9c0d", Metadata: map[string]any{"method": "cash", "amount": 225000}, IP: "103.28.12.4"}
}

func TestList(t *testing.T) {
	e := newEnv(t)
	e.store.Entries = []domain.Entry{sample(), {ID: "3d7e1f0a-5b2c-4c8d-9e6f-1a2b3c4d5e70", At: time.Unix(1_700_000_000, 0).UTC(), Action: "auth.sign_in"}}

	rec := e.do("GET", "/api/v1/audit-logs?limit=1&action=bill.", "admin", "")
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var body struct {
		Data []struct {
			ID    string
			At    string
			Actor struct {
				UserID *string `json:"user_id"`
				Name   string
				Role   string
			}
			Action    string
			PatientID *string `json:"patient_id"`
			Metadata  map[string]any
			IP        string
		}
		NextCursor *string `json:"next_cursor"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	d := body.Data[0]
	if len(body.Data) != 1 || d.At != "2026-11-29T08:02:11Z" || d.Actor.Name != "Budi Hartono" || d.PatientID == nil || d.Metadata["method"] != "cash" || d.IP != "103.28.12.4" {
		t.Fatalf("entry: %+v", body)
	}
	if body.NextCursor == nil {
		t.Fatal("next_cursor expected")
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("audit data must not be cached")
	}
	if e.store.LastList.FacilityID != fac || e.store.LastList.Action != "bill." {
		t.Fatalf("filter: %+v", e.store.LastList)
	}

	// Entries without a patient or actor serialise as null, not "".
	rec = e.do("GET", "/api/v1/audit-logs?limit=2", "admin", "")
	if !strings.Contains(rec.Body.String(), `"patient_id":null`) || !strings.Contains(rec.Body.String(), `"user_id":null`) {
		t.Fatalf("nulls: %s", rec.Body)
	}
}

func TestList_Errors(t *testing.T) {
	e := newEnv(t)
	tests := []struct {
		name, token, path string
		status            int
		code              string
	}{
		{"no token", "", "/api/v1/audit-logs", 401, "unauthorized"},
		{"doctor", "doctor", "/api/v1/audit-logs", 403, "forbidden"},
		{"patient context", "patient", "/api/v1/audit-logs", 403, "forbidden"},
		{"range", "admin", "/api/v1/audit-logs?from=2026-11-30&to=2026-11-01", 422, "invalid_request"},
		{"limit zero", "admin", "/api/v1/audit-logs?limit=0", 422, "invalid_request"},
		{"limit text", "admin", "/api/v1/audit-logs?limit=x", 422, "invalid_request"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := e.do("GET", tt.path, tt.token, "")
			if rec.Code != tt.status || code(t, rec) != tt.code {
				t.Fatalf("got %d %s, want %d %s", rec.Code, rec.Body, tt.status, tt.code)
			}
		})
	}
}

func TestAppendOnly_NoWriteRoutes(t *testing.T) {
	e := newEnv(t)
	for _, m := range []string{"PUT", "PATCH", "DELETE"} {
		for _, p := range []string{"/api/v1/audit-logs", "/api/v1/audit-logs/3d7e1f0a-5b2c-4c8d-9e6f-1a2b3c4d5e6f", "/api/v1/audit-logs/events"} {
			if rec := e.do(m, p, "admin", "{}"); rec.Code != 405 && rec.Code != 404 {
				t.Errorf("%s %s: want 405/404, got %d", m, p, rec.Code)
			}
		}
	}
	if rec := e.do("PUT", "/api/v1/audit-logs", "admin", "{}"); rec.Code != 405 {
		t.Fatalf("PUT on the collection: want 405, got %d", rec.Code)
	}
}

func TestExportCSV(t *testing.T) {
	e := newEnv(t)
	evil := sample()
	evil.Actor.Name = `=HYPERLINK("http://evil","x")`
	evil.Action = "+cmd"
	evil.ResourceID = "-1+1"
	evil.IP = "@sum"
	comma := sample()
	comma.Actor.Name = `Hartono, Budi "Pak"`
	e.store.Entries = []domain.Entry{evil, comma}

	rec := e.do("GET", "/api/v1/audit-logs/export?from=2026-11-01&to=2026-11-29", "admin", "")
	if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/csv; charset=utf-8") {
		t.Fatalf("%d %s", rec.Code, rec.Header())
	}
	body := rec.Body.String()
	if !strings.HasPrefix(body, "\xEF\xBB\xBF") {
		t.Fatal("CSV must start with a UTF-8 BOM")
	}
	rows, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(body, "\xEF\xBB\xBF"))).ReadAll()
	if err != nil || len(rows) != 3 {
		t.Fatalf("parse: %v %v", err, rows)
	}
	if strings.Join(rows[0], ",") != "When,Who,Role,Action,Resource,Resource ID,Patient ID,IP" {
		t.Fatalf("header: %v", rows[0])
	}
	for i, want := range []string{"2026-11-29T08:02:11Z", `'=HYPERLINK("http://evil","x")`, "staff", "'+cmd", "bill", "'-1+1", "a7b8c9d0-e1f2-4a3b-8c4d-5e6f7a8b9c0d", "'@sum"} {
		if rows[1][i] != want {
			t.Errorf("cell %d: got %q want %q", i, rows[1][i], want)
		}
	}
	if rows[2][1] != `Hartono, Budi "Pak"` {
		t.Fatalf("commas and quotes must round-trip: %q", rows[2][1])
	}
	if len(e.rec.Entries) != 1 || e.rec.Entries[0].Action != "audit.export" {
		t.Fatalf("export must be audited: %+v", e.rec.Entries)
	}

	for name, tc := range map[string]struct {
		token, path string
		status      int
	}{
		"doctor":     {"doctor", "/api/v1/audit-logs/export", 403},
		"bad format": {"admin", "/api/v1/audit-logs/export?format=xlsx", 422},
		"bad range":  {"admin", "/api/v1/audit-logs/export?from=2026-12-01&to=2026-11-01", 422},
	} {
		if rec := e.do("GET", tc.path, tc.token, ""); rec.Code != tc.status {
			t.Errorf("%s: got %d %s", name, rec.Code, rec.Body)
		}
	}

	e.store.Entries = make([]domain.Entry, domain.MaxExportRows+1)
	if rec := e.do("GET", "/api/v1/audit-logs/export", "admin", ""); rec.Code != 422 || code(t, rec) != "range_too_large" {
		t.Fatalf("too large: %d %s", rec.Code, rec.Body)
	}
}

func TestEventIntake(t *testing.T) {
	e := newEnv(t)
	ok := `{"action":"report.export","resource_type":"report","resource_id":"immunization_register","patient_id":null,"metadata":{"from":"2026-11-01","to":"2026-11-29"}}`
	rec := e.do("POST", "/api/v1/audit-logs/events", "staff", ok)
	if rec.Code != 202 || !strings.Contains(rec.Body.String(), `"id"`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if ev := e.store.Events[0]; ev.FacilityID != fac || ev.ActorRole != "staff" {
		t.Fatalf("event: %+v", ev)
	}

	tests := []struct {
		name, body string
		status     int
		code       string
	}{
		{"unknown action", `{"action":"patient.delete","resource_type":"patient"}`, 422, "invalid_action"},
		{"cannot set the actor", `{"action":"report.export","resource_type":"report","actor_id":"x"}`, 400, "invalid_request"},
		{"cannot set the facility", `{"action":"report.export","resource_type":"report","facility_id":"x"}`, 400, "invalid_request"},
		{"cannot set the time", `{"action":"report.export","resource_type":"report","created_at":"2020-01-01T00:00:00Z"}`, 400, "invalid_request"},
		{"cannot set the ip", `{"action":"report.export","resource_type":"report","ip":"1.1.1.1"}`, 400, "invalid_request"},
		{"bad metadata", `{"action":"report.export","resource_type":"report","metadata":{"name":"Budi"}}`, 422, "invalid_request"},
		{"not json", `nope`, 400, "invalid_request"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := e.do("POST", "/api/v1/audit-logs/events", "staff", tt.body)
			if rec.Code != tt.status || code(t, rec) != tt.code {
				t.Fatalf("got %d %s", rec.Code, rec.Body)
			}
		})
	}
	if rec := e.do("POST", "/api/v1/audit-logs/events", "patient", ok); rec.Code != 403 {
		t.Fatalf("no facility: %d", rec.Code)
	}
	if len(e.store.Events) != 1 {
		t.Fatalf("only the valid event may be stored, got %d", len(e.store.Events))
	}
}

func TestEventIntake_RateLimited(t *testing.T) {
	e := newEnv(t, auditloghttp.WithEventLimiter(httpx.NewLimiter(1, 2)))
	ok := `{"action":"receipt.print","resource_type":"bill"}`
	for i := 0; i < 2; i++ {
		if rec := e.do("POST", "/api/v1/audit-logs/events", "staff", ok); rec.Code != 202 {
			t.Fatalf("request %d: %d", i, rec.Code)
		}
	}
	rec := e.do("POST", "/api/v1/audit-logs/events", "staff", ok)
	if rec.Code != 429 || code(t, rec) != "too_many_requests" || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("want 429 too_many_requests with Retry-After, got %d %s", rec.Code, rec.Body)
	}
}
