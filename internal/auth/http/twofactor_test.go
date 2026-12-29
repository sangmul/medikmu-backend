package authhttp_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/auth/authtest"
	"github.com/sangmul/medikmu-backend/internal/auth/domain"
)

type tfEnabled struct {
	Enabled bool     `json:"enabled"`
	Codes   []string `json:"backup_codes"`
}

// enableTwoFactor runs setup + enable over HTTP and returns the secret and backup codes.
func (e *env) enableTwoFactor(t *testing.T, tok pair) (string, []string) {
	t.Helper()
	rec := e.do(t, "POST", "/api/v1/me/security/2fa/setup", tok.AccessToken, `{"password":"correct-horse"}`)
	var setup struct {
		Secret string `json:"secret"`
		URI    string `json:"otpauth_uri"`
		Expiry int    `json:"expires_in"`
	}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &setup) != nil || setup.Expiry != 600 || !strings.HasPrefix(setup.URI, "otpauth://totp/Medikmu:") {
		t.Fatalf("setup: %d %s", rec.Code, rec.Body)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("secret response is cacheable")
	}
	rec = e.do(t, "POST", "/api/v1/me/security/2fa/enable", tok.AccessToken, `{"code":"`+authtest.TOTPCode(setup.Secret, time.Now())+`"}`)
	var out tfEnabled
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &out) != nil || !out.Enabled || len(out.Codes) != 10 {
		t.Fatalf("enable: %d %s", rec.Code, rec.Body)
	}
	return setup.Secret, out.Codes
}

func TestTwoFactorEndpoints_RequireAuth(t *testing.T) {
	e := newEnv(t)
	for _, c := range [][2]string{{"GET", "/api/v1/me/security/2fa"}, {"POST", "/api/v1/me/security/2fa/setup"}, {"POST", "/api/v1/me/security/2fa/enable"},
		{"POST", "/api/v1/me/security/2fa/backup-codes"}, {"DELETE", "/api/v1/me/security/2fa"}} {
		if rec := e.do(t, c[0], c[1], "", `{}`); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s: want 401, got %d", c[0], c[1], rec.Code)
		}
	}
}

func TestTwoFactorEnrollmentEndpoints(t *testing.T) {
	e := newEnv(t)
	tok := e.staffToken(t, "dr@example.com", domain.RoleDoctor)

	rec := e.do(t, "GET", "/api/v1/me/security/2fa", tok.AccessToken, "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"enabled":false`) || !strings.Contains(rec.Body.String(), `"method":null`) {
		t.Fatalf("status before: %d %s", rec.Code, rec.Body)
	}
	if rec := e.do(t, "POST", "/api/v1/me/security/2fa/setup", tok.AccessToken, `{"password":"bad"}`); rec.Code != 403 || errCode(t, rec) != "invalid_credentials" {
		t.Fatalf("wrong password: %d %s", rec.Code, rec.Body)
	}
	if rec := e.do(t, "POST", "/api/v1/me/security/2fa/enable", tok.AccessToken, `{"code":"123456"}`); rec.Code != 409 || errCode(t, rec) != "two_step_setup_missing" {
		t.Fatalf("enable w/o setup: %d %s", rec.Code, rec.Body)
	}
	if rec := e.do(t, "POST", "/api/v1/me/security/2fa/backup-codes", tok.AccessToken, `{"password":"correct-horse"}`); rec.Code != 409 || errCode(t, rec) != "two_step_not_enabled" {
		t.Fatalf("backup codes before enable: %d %s", rec.Code, rec.Body)
	}
	e.do(t, "POST", "/api/v1/me/security/2fa/setup", tok.AccessToken, `{"password":"correct-horse"}`)
	if rec := e.do(t, "POST", "/api/v1/me/security/2fa/enable", tok.AccessToken, `{"code":"000000"}`); rec.Code != 400 || errCode(t, rec) != "otp_invalid" {
		t.Fatalf("wrong code: %d %s", rec.Code, rec.Body)
	}
	secretB32, codes := e.enableTwoFactor(t, tok)
	_ = codes

	rec = e.do(t, "GET", "/api/v1/me/security/2fa", tok.AccessToken, "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"enabled":true`) || !strings.Contains(rec.Body.String(), `"backup_codes_remaining":10`) ||
		!strings.Contains(rec.Body.String(), `"method":"authenticator"`) {
		t.Fatalf("status after: %d %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), secretB32) {
		t.Fatal("status response leaks the secret")
	}
	if rec := e.do(t, "POST", "/api/v1/me/security/2fa/setup", tok.AccessToken, `{"password":"correct-horse"}`); rec.Code != 409 || errCode(t, rec) != "two_step_already_enabled" {
		t.Fatalf("setup again: %d %s", rec.Code, rec.Body)
	}
	rec = e.do(t, "GET", "/api/v1/me/security", tok.AccessToken, "")
	if !strings.Contains(rec.Body.String(), `"two_step_enabled":true`) {
		t.Fatalf("security settings: %s", rec.Body)
	}
	rec = e.do(t, "POST", "/api/v1/me/security/2fa/backup-codes", tok.AccessToken, `{"password":"correct-horse"}`)
	var fresh tfEnabled
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &fresh) != nil || len(fresh.Codes) != 10 || fresh.Codes[0] == codes[0] {
		t.Fatalf("regenerate: %d %s", rec.Code, rec.Body)
	}
	// A patient (no facility) cannot enrol.
	reg := decodePair(t, e.do(t, "POST", "/api/v1/auth/register", "", `{"email":"pt@example.com","password":"correct-horse","full_name":"P"}`))
	if rec := e.do(t, "POST", "/api/v1/me/security/2fa/setup", reg.AccessToken, `{"password":"correct-horse"}`); rec.Code != 403 {
		t.Fatalf("patient: %d", rec.Code)
	}
}

func TestTwoFactorLoginEndpoints(t *testing.T) {
	e := newEnv(t)
	tok := e.staffToken(t, "dr@example.com", domain.RoleDoctor)
	login := func(extra string) *httptestRec {
		rec := e.do(t, "POST", "/api/v1/auth/login", "", `{"email":"dr@example.com","password":"correct-horse"`+extra+`}`)
		return &httptestRec{rec.Code, rec.Body.String()}
	}
	if r := login(""); r.code != 200 || !strings.Contains(r.body, `"access_token"`) || strings.Contains(r.body, "two_factor_required") {
		t.Fatalf("login without 2FA changed: %+v", r)
	}
	secretB32, codes := e.enableTwoFactor(t, tok)

	r := login("")
	var ch struct {
		Required bool     `json:"two_factor_required"`
		Token    string   `json:"challenge_token"`
		Expires  int      `json:"expires_in"`
		Methods  []string `json:"methods"`
	}
	if r.code != 200 || json.Unmarshal([]byte(r.body), &ch) != nil || !ch.Required || !strings.HasPrefix(ch.Token, "chl_") || ch.Expires != 300 ||
		len(ch.Methods) != 2 || strings.Contains(r.body, "access_token") {
		t.Fatalf("challenge: %+v", r)
	}
	second := func(token, code string, remember bool) *httptestRec {
		b, _ := json.Marshal(map[string]any{"challenge_token": token, "code": code, "remember_device": remember})
		rec := e.do(t, "POST", "/api/v1/auth/login/2fa", "", string(b))
		return &httptestRec{rec.Code, rec.Body.String()}
	}
	if r := second(ch.Token, "000000", false); r.code != 400 || !strings.Contains(r.body, "otp_invalid") {
		t.Fatalf("wrong code: %+v", r)
	}
	if r := second("chl_nope", "000000", false); r.code != 400 || !strings.Contains(r.body, "challenge_expired") {
		t.Fatalf("unknown challenge: %+v", r)
	}
	// The enrollment code is still the current step, so it counts as used: the backup code is the working path here.
	r = second(ch.Token, codes[0], true)
	var ok struct {
		Access string `json:"access_token"`
		Device string `json:"device_token"`
	}
	if r.code != 200 || json.Unmarshal([]byte(r.body), &ok) != nil || ok.Access == "" || !strings.HasPrefix(ok.Device, "dvc_") {
		t.Fatalf("second step: %+v", r)
	}
	if r := second(ch.Token, codes[1], false); r.code != 400 || !strings.Contains(r.body, "challenge_expired") {
		t.Fatalf("challenge reuse: %+v", r)
	}
	if r := login(`,"device_token":"` + ok.Device + `"`); r.code != 200 || !strings.Contains(r.body, `"access_token"`) {
		t.Fatalf("remembered device: %+v", r)
	}
	_ = secretB32

	// Disable: needs password and code; the working backup code turns it off.
	if rec := e.do(t, "DELETE", "/api/v1/me/security/2fa", tok.AccessToken, `{"password":"correct-horse","code":"000000"}`); rec.Code != 400 {
		t.Fatalf("disable wrong code: %d %s", rec.Code, rec.Body)
	}
	if rec := e.do(t, "DELETE", "/api/v1/me/security/2fa", tok.AccessToken, `{"password":"bad","code":"`+codes[2]+`"}`); rec.Code != 403 {
		t.Fatalf("disable wrong password: %d %s", rec.Code, rec.Body)
	}
	if rec := e.do(t, "DELETE", "/api/v1/me/security/2fa", tok.AccessToken, `{"password":"correct-horse","code":"`+codes[2]+`"}`); rec.Code != 204 {
		t.Fatalf("disable: %d %s", rec.Code, rec.Body)
	}
	if rec := e.do(t, "DELETE", "/api/v1/me/security/2fa", tok.AccessToken, `{"password":"correct-horse","code":"`+codes[3]+`"}`); rec.Code != 409 || errCode(t, rec) != "two_step_not_enabled" {
		t.Fatalf("disable again: %d %s", rec.Code, rec.Body)
	}
	if r := login(""); r.code != 200 || !strings.Contains(r.body, `"access_token"`) {
		t.Fatalf("login after disable: %+v", r)
	}
}

type httptestRec struct {
	code int
	body string
}
