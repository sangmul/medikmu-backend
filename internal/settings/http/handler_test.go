package settingshttp_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	settingsdomain "github.com/sangmul/medikmu-backend/internal/settings/domain"
	settingshttp "github.com/sangmul/medikmu-backend/internal/settings/http"
	"github.com/sangmul/medikmu-backend/internal/settings/service"
	"github.com/sangmul/medikmu-backend/internal/settings/settingstest"
)

const (
	facA  = "b0000000-0000-4000-8000-00000000000a"
	photo = "f0000000-0000-4000-8000-000000000001"
)

type files struct{}

func (files) ok(ids []string) error {
	for _, id := range ids {
		if id != photo {
			return settingsdomain.ErrFileNotFound
		}
	}
	return nil
}
func (f files) CheckAttachable(_ context.Context, _, _, _ string, ids []string) error {
	return f.ok(ids)
}
func (f files) AttachToFacility(_ context.Context, _, _, _ string, ids []string) error {
	return f.ok(ids)
}
func (files) DownloadURL(_ context.Context, _ authctx.Principal, id string) (string, error) {
	return "https://files.test/" + id, nil
}

type dir struct{}

func (dir) FullName(context.Context, string) (string, error) { return "dr. Anindya", nil }

type env struct{ srv http.Handler }

// tokens maps a bearer token to the principal it stands for.
var tokens = map[string]authctx.Principal{
	"doctor":  {UserID: "a0000000-0000-4000-8000-000000000001", FacilityID: facA, Role: "doctor"},
	"doctor2": {UserID: "a0000000-0000-4000-8000-000000000002", FacilityID: facA, Role: "doctor"},
	"admin":   {UserID: "a0000000-0000-4000-8000-000000000003", FacilityID: facA, Role: "admin"},
	"finance": {UserID: "a0000000-0000-4000-8000-000000000004", FacilityID: facA, Role: "finance"},
	"patient": {UserID: "a0000000-0000-4000-8000-000000000006"},
}

func newEnv(t *testing.T) *env {
	t.Helper()
	svc := service.New(settingstest.NewMemStore(), &audit.Memory{}, service.WithFiles(files{}), service.WithDirectory(dir{}),
		service.WithClock(func() time.Time { return time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC) }))
	verify := func(tok string) (authctx.Principal, error) {
		if p, ok := tokens[tok]; ok {
			return p, nil
		}
		return authctx.Principal{}, errors.New("invalid token")
	}
	return &env{srv: httpx.NewRouter(config.Config{}, settingshttp.New(svc, verify).Mount)}
}

func (e *env) do(t *testing.T, method, path, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	return rec
}

func errCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode %q: %v", rec.Body, err)
	}
	return env.Error.Code
}

func TestRequireAuth(t *testing.T) {
	e := newEnv(t)
	for _, c := range [][2]string{{"GET", "/api/v1/me/practitioner"}, {"PUT", "/api/v1/me/practitioner"}, {"GET", "/api/v1/me/call-settings"},
		{"PUT", "/api/v1/me/call-settings"}, {"DELETE", "/api/v1/me/call-settings"}, {"GET", "/api/v1/integrations"}, {"PUT", "/api/v1/integrations/satusehat"}} {
		if rec := e.do(t, c[0], c[1], "", `{}`); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s: want 401, got %d", c[0], c[1], rec.Code)
		}
	}
}

func TestPractitionerEndpoints(t *testing.T) {
	e := newEnv(t)
	rec := e.do(t, "GET", "/api/v1/me/practitioner", "doctor", "")
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" || !strings.Contains(rec.Body.String(), `"photo_file_id":null`) ||
		!strings.Contains(rec.Body.String(), `"str_number":null`) || !strings.Contains(rec.Body.String(), `"licence_verified":false`) ||
		!strings.Contains(rec.Body.String(), `"full_name":"dr. Anindya"`) {
		t.Fatalf("empty: %d %s", rec.Code, rec.Body)
	}
	for _, tok := range []string{"finance", "patient"} {
		if rec := e.do(t, "GET", "/api/v1/me/practitioner", tok, ""); rec.Code != 403 || errCode(t, rec) != "forbidden" {
			t.Errorf("%s: %d", tok, rec.Code)
		}
	}
	body := `{"specialty":"Pediatrics","title":"Pediatrician","bio":"Nine years.","photo_file_id":"` + photo + `",
		"credentials":{"str_number":"1234567890123456","str_expiry":"2029-08-31","sip_number":"503/1234/SIP-D/2025","sip_expiry":"2028-03-14"}}`
	rec = e.do(t, "PUT", "/api/v1/me/practitioner", "doctor", body)
	var got struct {
		FacilityID string `json:"facility_id"`
		Specialty  string `json:"specialty"`
		PhotoURL   string `json:"photo_url"`
		Creds      struct {
			STR  string  `json:"str_number"`
			STRA *string `json:"stra_number"`
		} `json:"credentials"`
	}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &got) != nil || got.Specialty != "Pediatrics" || got.FacilityID != facA ||
		got.PhotoURL != "https://files.test/"+photo || got.Creds.STR != "1234567890123456" || got.Creds.STRA != nil {
		t.Fatalf("put: %d %s", rec.Code, rec.Body)
	}
	// Photo omitted keeps it; null removes it; credentials omitted keep; "" clears one.
	rec = e.do(t, "PUT", "/api/v1/me/practitioner", "doctor", `{"specialty":"Pediatrics","credentials":{"sip_number":""}}`)
	if !strings.Contains(rec.Body.String(), `"photo_file_id":"`+photo+`"`) || !strings.Contains(rec.Body.String(), `"sip_number":null`) ||
		!strings.Contains(rec.Body.String(), `"str_number":"1234567890123456"`) {
		t.Fatalf("omitted keys: %s", rec.Body)
	}
	rec = e.do(t, "PUT", "/api/v1/me/practitioner", "doctor", `{"specialty":"Pediatrics","photo_file_id":null}`)
	if !strings.Contains(rec.Body.String(), `"photo_file_id":null`) || !strings.Contains(rec.Body.String(), `"photo_url":null`) {
		t.Fatalf("photo null: %s", rec.Body)
	}
	// Errors.
	for name, c := range map[string]struct {
		body string
		code int
		err  string
	}{
		"missing specialty":  {`{"title":"x"}`, 422, "validation_failed"},
		"bad str":            {`{"specialty":"A","credentials":{"str_number":"123"}}`, 422, "validation_failed"},
		"unknown field":      {`{"specialty":"A","bogus":1}`, 400, "invalid_request"},
		"unknown credential": {`{"specialty":"A","credentials":{"npwp":"1"}}`, 400, "invalid_request"},
		"foreign photo":      {`{"specialty":"A","photo_file_id":"f0000000-0000-4000-8000-0000000000ff"}`, 404, "file_not_found"},
		"not json":           {`nope`, 400, "invalid_request"},
	} {
		if rec := e.do(t, "PUT", "/api/v1/me/practitioner", "doctor", c.body); rec.Code != c.code || errCode(t, rec) != c.err {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
}

func TestCallSettingsEndpoints(t *testing.T) {
	e := newEnv(t)
	rec := e.do(t, "GET", "/api/v1/me/call-settings", "doctor", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"repeat":2`) || !strings.Contains(rec.Body.String(), `{nama}`) {
		t.Fatalf("defaults: %d %s", rec.Code, rec.Body)
	}
	if rec := e.do(t, "GET", "/api/v1/me/call-settings", "finance", ""); rec.Code != 403 {
		t.Fatalf("finance: %d", rec.Code)
	}
	body := `{"speech":"Pasien {nama}, ke {ruang}, {dokter}.","screen":"Ke {ruang}","room":"Ruang 2, Poli Anak","repeat":3,"rate":1.2,"voice":""}`
	rec = e.do(t, "PUT", "/api/v1/me/call-settings", "doctor", body)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"repeat":3`) || !strings.Contains(rec.Body.String(), `"rate":1.2`) {
		t.Fatalf("put: %d %s", rec.Code, rec.Body)
	}
	// Per user.
	if rec := e.do(t, "GET", "/api/v1/me/call-settings", "doctor2", ""); !strings.Contains(rec.Body.String(), `"repeat":2`) {
		t.Fatalf("another user: %s", rec.Body)
	}
	for name, c := range map[string]struct{ body, err string }{
		"placeholder": {`{"speech":"Hai {pasien}","repeat":2,"rate":1}`, "unknown_placeholder"},
		"repeat 9":    {`{"speech":"Hai","repeat":9,"rate":1}`, "validation_failed"},
		"repeat 2.5":  {`{"speech":"Hai","repeat":2.5,"rate":1}`, "validation_failed"},
		"no repeat":   {`{"speech":"Hai","rate":1}`, "validation_failed"},
		"no rate":     {`{"speech":"Hai","repeat":2}`, "validation_failed"},
		"rate 2":      {`{"speech":"Hai","repeat":2,"rate":2}`, "validation_failed"},
		"no speech":   {`{"repeat":2,"rate":1}`, "validation_failed"},
	} {
		if rec := e.do(t, "PUT", "/api/v1/me/call-settings", "doctor", c.body); rec.Code != 422 || errCode(t, rec) != c.err {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	if rec := e.do(t, "PUT", "/api/v1/me/call-settings", "doctor", `{"speech":"Hai","repeat":2,"rate":1,"extra":1}`); rec.Code != 400 {
		t.Fatalf("unknown field: %d", rec.Code)
	}
	rec = e.do(t, "DELETE", "/api/v1/me/call-settings", "doctor", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"repeat":2`) || !strings.Contains(rec.Body.String(), `"rate":0.9`) {
		t.Fatalf("reset: %d %s", rec.Code, rec.Body)
	}
}

func TestIntegrationEndpoints(t *testing.T) {
	e := newEnv(t)
	rec := e.do(t, "GET", "/api/v1/integrations", "finance", "")
	var list struct {
		Data []struct {
			Key       string  `json:"key"`
			Scope     string  `json:"scope"`
			Launched  bool    `json:"launched"`
			Connected bool    `json:"connected"`
			At        *string `json:"connected_at"`
			Status    string  `json:"status"`
		} `json:"data"`
	}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &list) != nil || len(list.Data) != 7 || list.Data[0].Key != "satusehat" || list.Data[0].Status != "available" || list.Data[0].At != nil {
		t.Fatalf("list: %d %s", rec.Code, rec.Body)
	}
	if rec := e.do(t, "GET", "/api/v1/integrations", "patient", ""); rec.Code != 403 {
		t.Fatalf("patient: %d", rec.Code)
	}
	if rec := e.do(t, "PUT", "/api/v1/integrations/satusehat", "doctor", `{"connected":true}`); rec.Code != 403 || errCode(t, rec) != "forbidden" {
		t.Fatalf("doctor facility app: %d %s", rec.Code, rec.Body)
	}
	rec = e.do(t, "PUT", "/api/v1/integrations/satusehat", "admin", `{"connected":true}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"status":"active"`) || strings.Contains(rec.Body.String(), `"connected_at":null`) {
		t.Fatalf("connect: %d %s", rec.Code, rec.Body)
	}
	if rec := e.do(t, "PUT", "/api/v1/integrations/google_calendar", "doctor", `{"connected":true}`); rec.Code != 200 {
		t.Fatalf("calendar: %d %s", rec.Code, rec.Body)
	}
	if rec := e.do(t, "PUT", "/api/v1/integrations/nope", "admin", `{"connected":true}`); rec.Code != 404 || errCode(t, rec) != "integration_not_found" {
		t.Fatalf("unknown: %d %s", rec.Code, rec.Body)
	}
	if rec := e.do(t, "PUT", "/api/v1/integrations/medikmu_lab", "admin", `{"connected":true}`); rec.Code != 409 || errCode(t, rec) != "integration_unavailable" {
		t.Fatalf("unlaunched: %d %s", rec.Code, rec.Body)
	}
	for _, body := range []string{`{}`, `{"connected":"yes"}`, `{"connected":true,"x":1}`} {
		if rec := e.do(t, "PUT", "/api/v1/integrations/satusehat", "admin", body); rec.Code != 400 && rec.Code != 422 {
			t.Errorf("body %s: %d", body, rec.Code)
		}
	}
	// The doctor's calendar is theirs alone.
	rec = e.do(t, "GET", "/api/v1/integrations", "doctor2", "")
	if strings.Count(rec.Body.String(), `"connected":true`) != 1 { // only the facility-wide SATUSEHAT
		t.Fatalf("doctor2 view: %s", rec.Body)
	}
}
