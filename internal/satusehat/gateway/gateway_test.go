package gateway_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/satusehat/domain"
	"github.com/sangmul/medikmu-backend/internal/satusehat/gateway"
)

type fake struct {
	tokens   atomic.Int32
	rejectAt atomic.Int32 // answer 401 to the next n FHIR calls
	fhir     func(w http.ResponseWriter, r *http.Request)
	kyc      func(w http.ResponseWriter, r *http.Request)
}

func (f *fake) server(t *testing.T) *gateway.Client {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /oauth2/v1/accesstoken", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.URL.Query().Get("grant_type") != "client_credentials" || r.PostForm.Get("client_id") != "cid" || r.PostForm.Get("client_secret") != "sec" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"issue":[{"code":"invalid"}]}`))
			return
		}
		n := f.tokens.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok" + string(rune('0'+n)), "expires_in": "3599"})
	})
	mux.HandleFunc("/fhir-r4/v1/", func(w http.ResponseWriter, r *http.Request) {
		if f.rejectAt.Add(-1) >= 0 || r.Header.Get("Authorization") == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.fhir(w, r)
	})
	mux.HandleFunc("/kyc/v1/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.kyc(w, r)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return gateway.New(gateway.Config{AuthURL: srv.URL + "/oauth2/v1/", FHIRURL: srv.URL + "/fhir-r4/v1"})
}

var good = domain.Credentials{OrganizationID: "org", ClientID: "cid", ClientSecret: "sec"}

func code(t *testing.T, err error) (string, bool) {
	t.Helper()
	var ge *domain.GatewayError
	if !errors.As(err, &ge) {
		t.Fatalf("want a GatewayError, got %v", err)
	}
	return ge.Code, ge.Retryable
}

func TestToken(t *testing.T) {
	f := &fake{}
	status := http.StatusOK
	f.fhir = func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/fhir-r4/v1/Organization/org" {
			t.Errorf("the test must read the facility's organisation, asked %s", r.URL.Path)
		}
		w.WriteHeader(status)
	}
	c := f.server(t)
	ctx := context.Background()
	if err := c.Token(ctx, good); err != nil {
		t.Fatal(err)
	}
	// A token that cannot read data (no API product) or an unknown organisation must show up in the test.
	for st, want := range map[int]string{401: domain.CodeAuthFailed, 404: domain.CodeRejected} {
		status = st
		if cde, _ := code(t, c.Token(ctx, good)); cde != want {
			t.Fatalf("organisation read answering %d: %s, want %s", st, cde, want)
		}
	}
	bad := good
	bad.ClientSecret = "nope"
	if c, retry := code(t, c.Token(ctx, bad)); c != domain.CodeAuthFailed || retry {
		t.Fatalf("bad secret: %s retry=%v", c, retry)
	}
}

func TestFindPatient(t *testing.T) {
	f := &fake{}
	f.fhir = func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("identifier") != gateway.NIKSystem+"|3174010101200001" {
			_ = json.NewEncoder(w).Encode(map[string]any{"resourceType": "Bundle", "total": 0})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"resourceType": "Bundle", "entry": []any{map[string]any{"resource": map[string]any{"resourceType": "Patient", "id": "P02478375538"}}}})
	}
	c := f.server(t)
	ctx := context.Background()
	ihs, err := c.FindPatient(ctx, good, "3174010101200001")
	if err != nil || ihs != "P02478375538" {
		t.Fatalf("found: %q %v", ihs, err)
	}
	if cde, retry := code(t, func() error { _, err := c.FindPatient(ctx, good, "3174010101200002"); return err }()); cde != domain.CodePatientNotFound || retry {
		t.Fatalf("unknown NIK: %s retry=%v", cde, retry)
	}
	if got := f.tokens.Load(); got != 1 {
		t.Fatalf("the token must be reused, asked %d times", got)
	}
}

func TestExpiredTokenIsRenewedOnce(t *testing.T) {
	f := &fake{}
	f.fhir = func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"entry": []any{map[string]any{"resource": map[string]any{"id": "P1"}}}})
	}
	c := f.server(t)
	f.rejectAt.Store(1)
	if ihs, err := c.FindPatient(context.Background(), good, "3174010101200001"); err != nil || ihs != "P1" {
		t.Fatalf("%q %v", ihs, err)
	}
	if got := f.tokens.Load(); got != 2 {
		t.Fatalf("want a second token after the 401, got %d", got)
	}
	f.rejectAt.Store(5) // a platform that keeps refusing is an auth failure, not a loop
	if cde, retry := code(t, func() error { _, err := c.FindPatient(context.Background(), good, "3174010101200001"); return err }()); cde != domain.CodeAuthFailed || retry {
		t.Fatalf("%s %v", cde, retry)
	}
}

func TestSubmit(t *testing.T) {
	f := &fake{}
	status := http.StatusCreated
	f.fhir = func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil || b["type"] != "transaction" || r.Header.Get("Content-Type") != "application/fhir+json" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"resourceType": "Bundle", "entry": []any{map[string]any{"response": map[string]any{"location": "Encounter/abc-123/_history/1"}}}})
	}
	c := f.server(t)
	ctx := context.Background()
	id, err := c.Submit(ctx, good, map[string]any{"resourceType": "Bundle", "type": "transaction"})
	if err != nil || id != "abc-123" {
		t.Fatalf("%q %v", id, err)
	}
	for st, want := range map[int]struct {
		code  string
		retry bool
	}{500: {domain.CodeUnavailable, true}, 429: {domain.CodeUnavailable, true}, 422: {domain.CodeRejected, false}, 403: {domain.CodeAuthFailed, false}} {
		status = st
		cde, retry := code(t, func() error { _, err := c.Submit(ctx, good, map[string]any{"type": "transaction"}); return err }())
		if cde != want.code || retry != want.retry {
			t.Fatalf("status %d: %s %v", st, cde, retry)
		}
	}
}

func TestUnreachable(t *testing.T) {
	c := gateway.New(gateway.Config{AuthURL: "http://127.0.0.1:1/oauth2", FHIRURL: "http://127.0.0.1:1/fhir"}, gateway.WithClock(time.Now))
	if cde, retry := code(t, c.Token(context.Background(), good)); cde != domain.CodeUnavailable || !retry {
		t.Fatalf("%s %v", cde, retry)
	}
}

func TestFindPrefersTheActiveRecord(t *testing.T) {
	f := &fake{}
	f.fhir = func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/fhir-r4/v1/Practitioner" || r.URL.Query().Get("identifier") != gateway.NIKSystem+"|7209061211900001" {
			_ = json.NewEncoder(w).Encode(map[string]any{"resourceType": "Bundle", "total": 0})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"entry": []any{
			map[string]any{"resource": map[string]any{"id": "old", "active": false}},
			map[string]any{"resource": map[string]any{"id": "10006926841", "active": true}},
		}})
	}
	c := f.server(t)
	ctx := context.Background()
	if id, err := c.FindPractitioner(ctx, good, "7209061211900001"); err != nil || id != "10006926841" {
		t.Fatalf("%q %v", id, err)
	}
	if cde, retry := code(t, func() error { _, err := c.FindPractitioner(ctx, good, "7209061211900002"); return err }()); cde != domain.CodePractitionerNotFound || retry {
		t.Fatalf("%s %v", cde, retry)
	}
}

func TestCreateLocation(t *testing.T) {
	f := &fake{}
	var got map[string]any
	f.fhir = func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/fhir-r4/v1/Location" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"resourceType": "Location", "id": "loc-77"})
	}
	c := f.server(t)
	id, err := c.CreateLocation(context.Background(), good, "fac-key", "Praktik Uji")
	if err != nil || id != "loc-77" {
		t.Fatalf("%q %v", id, err)
	}
	raw, _ := json.Marshal(got)
	for _, want := range []string{`"managingOrganization":{"reference":"Organization/org"}`, `/location/org`, `"value":"fac-key"`, `"name":"Praktik Uji"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("location lacks %s: %s", want, raw)
		}
	}
}

func TestKYC(t *testing.T) {
	f := &fake{}
	var chBody, urlBody map[string]any
	f.kyc = func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/kyc/v1/challenge-code":
			_ = json.NewDecoder(r.Body).Decode(&chBody)
			_, _ = w.Write([]byte(`{"metadata":{"code":200,"message":"OK"},"data":{"nik":"x","name":"y","ihs_number":"P0001","challenge_code":804821,"created_timestamp":"2026-12-29T10:00:00+07:00","expired_timestamp":"2026-12-29T10:05:00+07:00"}}`))
		case "/kyc/v1/generate-url":
			_ = json.NewDecoder(r.Body).Decode(&urlBody)
			_, _ = w.Write([]byte(`{"metadata":{"code":200,"message":"OK"},"data":{"agent_name":"dr","agent_nik":"n","token":"t","url":"https://example.test/kyc/v1/validation-web/t"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}
	c := f.server(t)
	ctx := context.Background()
	ch, err := c.KYCChallenge(ctx, good, "3174011003220001", "Budi Uji")
	if err != nil || ch.IHS != "P0001" || ch.Code != "804821" || ch.Expires.UTC().Format("15:04") != "03:05" {
		t.Fatalf("%+v %v", ch, err)
	}
	if m := chBody["metadata"].(map[string]any); m["method"] != "request_per_nik" {
		t.Errorf("method: %v", chBody)
	}
	if d := chBody["data"].(map[string]any); d["nik"] != "3174011003220001" || d["name"] != "Budi Uji" {
		t.Errorf("data: %v", chBody)
	}
	u, err := c.KYCValidationURL(ctx, good, "dr. Rina", "7209061211900001")
	if err != nil || u != "https://example.test/kyc/v1/validation-web/t" {
		t.Fatalf("%q %v", u, err)
	}
	if urlBody["agent_name"] != "dr. Rina" || urlBody["agent_nik"] != "7209061211900001" || !strings.HasPrefix(urlBody["public_key"].(string), "-----BEGIN PUBLIC KEY-----") {
		t.Errorf("generate-url body: %v", urlBody)
	}
	// HTTP 200 with an error in the metadata is a rejection too.
	f.kyc = func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"metadata":{"code":"400","message":"Error: Bad Request"},"data":{"error":"Failed to decrypt message"}}`))
	}
	if cde, retry := code(t, func() error { _, err := c.KYCChallenge(ctx, good, "1", "x"); return err }()); cde != domain.CodeRejected || retry {
		t.Fatalf("metadata error: %s %v", cde, retry)
	}
	// An error from the platform is classified, not leaked.
	f.kyc = func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusBadRequest) }
	if cde, retry := code(t, func() error { _, err := c.KYCChallenge(ctx, good, "1", "x"); return err }()); cde != domain.CodeRejected || retry {
		t.Fatalf("%s %v", cde, retry)
	}
}
