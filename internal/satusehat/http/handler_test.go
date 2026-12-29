package satusehathttp_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/satusehat/domain"
	satusehathttp "github.com/sangmul/medikmu-backend/internal/satusehat/http"
	"github.com/sangmul/medikmu-backend/internal/satusehat/service"
)

type fakeSvc struct {
	err  error
	view service.View
	in   service.Input
}

func (f *fakeSvc) Save(_ context.Context, _ authctx.Principal, in service.Input) (service.View, error) {
	f.in = in
	return f.view, f.err
}
func (f *fakeSvc) View(context.Context, authctx.Principal) (service.View, error) {
	return f.view, f.err
}
func (f *fakeSvc) Test(context.Context, authctx.Principal) (string, error) {
	return "auth_failed", f.err
}
func (f *fakeSvc) Retry(context.Context, authctx.Principal) (int, error) { return 2, f.err }
func (f *fakeSvc) Practitioners(context.Context, authctx.Principal) ([]domain.Practitioner, error) {
	return []domain.Practitioner{{UserID: "d1", Name: "dr. Uji", HasNIK: true, IHS: "10006926841"}}, f.err
}
func (f *fakeSvc) SavePractitionerNIK(_ context.Context, _ authctx.Principal, userID, nik string) error {
	f.in = service.Input{OrganizationID: userID, ClientSecret: nik}
	return f.err
}
func (f *fakeSvc) StartKYC(_ context.Context, _ authctx.Principal, patientID string) (service.KYC, error) {
	f.in = service.Input{OrganizationID: patientID}
	return service.KYC{PatientName: "Budi Uji", IHS: "P1", Code: "804821", URL: "https://example.test/v/t", Expires: time.Date(2026, 12, 29, 3, 5, 0, 0, time.UTC)}, f.err
}
func (f *fakeSvc) SyncNow(context.Context, authctx.Principal) (service.Result, error) {
	return service.Result{Sent: 1}, f.err
}

func do(t *testing.T, f *fakeSvc, method, path, body, token string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	satusehathttp.New(f, func(tok string) (authctx.Principal, error) {
		return authctx.Principal{UserID: "u", FacilityID: "f", Role: "admin"}, nil
	}).Mount(mux)
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func TestRoutes(t *testing.T) {
	now := time.Date(2026, 12, 28, 1, 2, 3, 0, time.UTC)
	ok := true
	f := &fakeSvc{view: service.View{Connected: true, Connection: domain.Connection{OrganizationID: "org-1", ClientID: "cid", Enabled: true, EnabledSince: &now, LastCheckOK: &ok},
		Queue: domain.Queue{Pending: 1, Sent: 2, Failed: 1}, Failures: []domain.Failure{{ID: "j1", AppointmentID: "a1", Code: "rejected", Attempts: 1, At: now}}, Recent: []domain.Sent{{AppointmentID: "a2", EncounterID: "enc-77", At: now}}}}

	for _, r := range [][2]string{{"GET", "/api/v1/compliance/satusehat/connection"}, {"PUT", "/api/v1/compliance/satusehat/connection"},
		{"POST", "/api/v1/compliance/satusehat/connection/test"}, {"POST", "/api/v1/compliance/satusehat/queue/retry"}, {"POST", "/api/v1/compliance/satusehat/queue/sync"}} {
		if rec := do(t, f, r[0], r[1], `{}`, ""); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without a token: %d", r[0], r[1], rec.Code)
		}
	}

	rec := do(t, f, "PUT", "/api/v1/compliance/satusehat/connection", `{"organization_id":"org-1","client_id":"cid","client_secret":"hunter2-hunter2","enabled":true}`, "t")
	if rec.Code != 200 || f.in.ClientSecret != "hunter2-hunter2" || !f.in.Enabled {
		t.Fatalf("put: %d %s %+v", rec.Code, rec.Body, f.in)
	}
	body := rec.Body.String()
	if strings.Contains(body, "hunter2") || !strings.Contains(body, `"has_secret":true`) || !strings.Contains(body, `"pending":1`) || !strings.Contains(body, `"code":"rejected"`) || !strings.Contains(body, `"encounter_id":"enc-77"`) {
		t.Fatalf("response: %s", body)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Error("the connection must not be cached")
	}
	if rec := do(t, f, "PUT", "/api/v1/compliance/satusehat/connection", `{"client_secret":"x","extra":1}`, "t"); rec.Code != 400 {
		t.Errorf("unknown field: %d", rec.Code)
	}
	if rec := do(t, f, "POST", "/api/v1/compliance/satusehat/connection/test", "", "t"); !strings.Contains(rec.Body.String(), `"ok":false`) || !strings.Contains(rec.Body.String(), "auth_failed") {
		t.Errorf("test: %s", rec.Body)
	}
	if rec := do(t, f, "POST", "/api/v1/compliance/satusehat/queue/retry", "", "t"); !strings.Contains(rec.Body.String(), `"requeued":2`) {
		t.Errorf("retry: %s", rec.Body)
	}

	empty := &fakeSvc{}
	if rec := do(t, empty, "GET", "/api/v1/compliance/satusehat/connection", "", "t"); !strings.Contains(rec.Body.String(), `"connected":false`) {
		t.Errorf("not connected: %s", rec.Body)
	}
	for err, want := range map[error]int{domain.ErrForbidden: 403, domain.ErrNotConnected: 409, domain.ErrNoEncryptionKey: 503, &domain.ValidationError{Fields: map[string]string{"x": "y"}}: 422} {
		if rec := do(t, &fakeSvc{err: err}, "GET", "/api/v1/compliance/satusehat/connection", "", "t"); rec.Code != want {
			t.Errorf("%v: %d, want %d", err, rec.Code, want)
		}
	}
}

func TestPractitionerRoutes(t *testing.T) {
	f := &fakeSvc{}
	rec := do(t, f, "GET", "/api/v1/compliance/satusehat/practitioners", "", "t")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"has_nik":true`) || !strings.Contains(rec.Body.String(), `"ihs_number":"10006926841"`) || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), `"nik"`) {
		t.Fatal("a NIK must never be listed")
	}
	if rec := do(t, f, "PUT", "/api/v1/compliance/satusehat/practitioners/d1", `{"nik":"7209061211900001"}`, "t"); rec.Code != 204 || f.in.OrganizationID != "d1" || f.in.ClientSecret != "7209061211900001" {
		t.Fatalf("%d %s %+v", rec.Code, rec.Body, f.in)
	}
	if rec := do(t, f, "PUT", "/api/v1/compliance/satusehat/practitioners/d1", `{"nik":"1","x":2}`, "t"); rec.Code != 400 {
		t.Errorf("unknown field: %d", rec.Code)
	}
	if rec := do(t, f, "PUT", "/api/v1/compliance/satusehat/practitioners/d1", `{"nik":"7209061211900001"}`, ""); rec.Code != 401 {
		t.Errorf("no token: %d", rec.Code)
	}
	for err, want := range map[error]int{domain.ErrNotFound: 404, domain.ErrForbidden: 403, &domain.ValidationError{Fields: map[string]string{"nik": "16 digits"}}: 422} {
		if rec := do(t, &fakeSvc{err: err}, "PUT", "/api/v1/compliance/satusehat/practitioners/d1", `{"nik":"7209061211900001"}`, "t"); rec.Code != want {
			t.Errorf("%v: %d, want %d", err, rec.Code, want)
		}
	}
}

func TestKYCRoute(t *testing.T) {
	f := &fakeSvc{}
	rec := do(t, f, "POST", "/api/v1/compliance/satusehat/kyc", `{"patient_id":"p1"}`, "t")
	if rec.Code != 200 || f.in.OrganizationID != "p1" || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	for _, want := range []string{`"challenge_code":"804821"`, `"validation_url":"https://example.test/v/t"`, `"challenge_expires_at":"2026-12-29T03:05:00Z"`, `"ihs_number":"P1"`} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("missing %s in %s", want, rec.Body)
		}
	}
	if rec := do(t, f, "POST", "/api/v1/compliance/satusehat/kyc", `{"patient_id":"p1"}`, ""); rec.Code != 401 {
		t.Errorf("no token: %d", rec.Code)
	}
	for err, want := range map[error]int{
		domain.ErrPatientNoNIK: 409, domain.ErrOperatorNoNIK: 409, domain.ErrNotFound: 404, domain.ErrForbidden: 403, domain.ErrNotConnected: 409,
		&domain.GatewayError{Code: domain.CodeUnavailable}: 502,
	} {
		if rec := do(t, &fakeSvc{err: err}, "POST", "/api/v1/compliance/satusehat/kyc", `{"patient_id":"p1"}`, "t"); rec.Code != want {
			t.Errorf("%v: %d, want %d", err, rec.Code, want)
		}
	}
	if rec := do(t, &fakeSvc{err: domain.ErrPatientNoNIK}, "POST", "/api/v1/compliance/satusehat/kyc", `{"patient_id":"p1"}`, "t"); !strings.Contains(rec.Body.String(), `"patient_nik_missing"`) {
		t.Errorf("code: %s", rec.Body)
	}
}
