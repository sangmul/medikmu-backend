package authhttp_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/auth/domain"
)

// staffToken registers a user, makes them a doctor of fac-1 and returns the facility-scoped pair.
func (e *env) staffToken(t *testing.T, email, role string) pair {
	t.Helper()
	body := `{"email":"` + email + `","password":"correct-horse","full_name":"Budi"}`
	reg := decodePair(t, e.do(t, "POST", "/api/v1/auth/register", "", body))
	p, _ := e.svc.VerifyAccessToken(reg.AccessToken)
	e.store.AddMembership(p.UserID, "fac-1", role)
	rec := e.do(t, "POST", "/api/v1/auth/switch-facility", reg.AccessToken,
		`{"refresh_token":"`+reg.RefreshToken+`","facility_id":"fac-1"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("switch: %d %s", rec.Code, rec.Body)
	}
	return decodePair(t, rec)
}

func TestSecurityEndpoints_RequireAuth(t *testing.T) {
	e := newEnv(t)
	for _, c := range [][2]string{{"GET", "/api/v1/me/sessions"}, {"DELETE", "/api/v1/me/sessions/x"}, {"POST", "/api/v1/me/sessions/revoke-others"},
		{"GET", "/api/v1/me/security/activity"}, {"GET", "/api/v1/me/security"}, {"PUT", "/api/v1/me/security"},
		{"PUT", "/api/v1/me/signing-pin"}, {"POST", "/api/v1/me/signing-pin/verify"}} {
		if rec := e.do(t, c[0], c[1], "", `{}`); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s: want 401, got %d", c[0], c[1], rec.Code)
		}
	}
}

func TestSessionsEndpoints(t *testing.T) {
	e := newEnv(t)
	tok := e.staffToken(t, "dr@example.com", domain.RoleDoctor)
	second := decodePair(t, e.do(t, "POST", "/api/v1/auth/login", "", `{"email":"dr@example.com","password":"correct-horse"}`))
	_ = second

	rec := e.do(t, "GET", "/api/v1/me/sessions", tok.AccessToken, "")
	var list struct {
		Data []struct {
			ID      string `json:"id"`
			Current bool   `json:"current"`
			Loc     any    `json:"approx_location"`
		} `json:"data"`
	}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &list) != nil || len(list.Data) != 2 {
		t.Fatalf("list: %d %s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), `"approx_location":null`) || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("shape/headers: %s", rec.Body)
	}
	var other string
	for _, s := range list.Data {
		if !s.Current {
			other = s.ID
		}
	}
	if rec := e.do(t, "DELETE", "/api/v1/me/sessions/"+other, tok.AccessToken, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("revoke: %d %s", rec.Code, rec.Body)
	}
	rec = e.do(t, "DELETE", "/api/v1/me/sessions/"+other, tok.AccessToken, "")
	if rec.Code != http.StatusNotFound || errCode(t, rec) != "session_not_found" {
		t.Fatalf("revoke again: %d %s", rec.Code, rec.Body)
	}
	// The revoked device can no longer refresh.
	if rec := e.do(t, "POST", "/api/v1/auth/refresh", "", `{"refresh_token":"`+second.RefreshToken+`"}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("refresh after revoke: %d", rec.Code)
	}
	rec = e.do(t, "POST", "/api/v1/me/sessions/revoke-others", tok.AccessToken, `{}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"revoked":0`) {
		t.Fatalf("revoke-others: %d %s", rec.Code, rec.Body)
	}
}

func TestSessionRecordsDeviceHeaders(t *testing.T) {
	e := newEnv(t)
	e.do(t, "POST", "/api/v1/auth/register", "", `{"email":"p@example.com","password":"correct-horse","full_name":"P"}`)
	req := newReq("POST", "/api/v1/auth/login", `{"email":"p@example.com","password":"correct-horse"}`)
	req.Header.Set("X-Device-Name", "Pixel 8 Pro")
	req.Header.Set("X-Platform", "android")
	rec := serve(e, req)
	tok := decodePair(t, rec)
	rec = e.do(t, "GET", "/api/v1/me/sessions", tok.AccessToken, "")
	if !strings.Contains(rec.Body.String(), `"device_name":"Pixel 8 Pro"`) || !strings.Contains(rec.Body.String(), `"platform":"android"`) {
		t.Fatalf("headers not used: %s", rec.Body)
	}
}

func TestSecuritySettingsEndpoints(t *testing.T) {
	e := newEnv(t)
	tok := e.staffToken(t, "dr@example.com", domain.RoleDoctor)
	rec := e.do(t, "GET", "/api/v1/me/security", tok.AccessToken, "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"auto_lock_minutes":15`) || !strings.Contains(rec.Body.String(), `"signing_pin_set":false`) {
		t.Fatalf("get: %d %s", rec.Code, rec.Body)
	}
	rec = e.do(t, "PUT", "/api/v1/me/security", tok.AccessToken, `{"auto_lock_minutes":5}`)
	if rec.Code != 422 || errCode(t, rec) != "validation_failed" {
		t.Fatalf("missing fields: %d %s", rec.Code, rec.Body)
	}
	rec = e.do(t, "PUT", "/api/v1/me/security", tok.AccessToken,
		`{"auto_lock_minutes":9,"pin_on_lab_review":true,"failed_signin_alert":true,"sms_backup":false}`)
	if rec.Code != 422 {
		t.Fatalf("bad value: %d %s", rec.Code, rec.Body)
	}
	rec = e.do(t, "PUT", "/api/v1/me/security", tok.AccessToken,
		`{"auto_lock_minutes":0,"pin_on_lab_review":false,"failed_signin_alert":true,"sms_backup":true,"signing_pin_set":true}`)
	if rec.Code != 422 || errCode(t, rec) != "phone_not_verified" {
		t.Fatalf("sms: %d %s", rec.Code, rec.Body)
	}
	rec = e.do(t, "PUT", "/api/v1/me/security", tok.AccessToken,
		`{"auto_lock_minutes":0,"pin_on_lab_review":false,"failed_signin_alert":true,"sms_backup":false,"signing_pin_set":true}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"auto_lock_minutes":0`) || !strings.Contains(rec.Body.String(), `"signing_pin_set":false`) {
		t.Fatalf("put: %d %s", rec.Code, rec.Body)
	}
	// A patient (no facility) has no security settings.
	reg := decodePair(t, e.do(t, "POST", "/api/v1/auth/register", "", `{"email":"pt@example.com","password":"correct-horse","full_name":"P"}`))
	if rec := e.do(t, "GET", "/api/v1/me/security", reg.AccessToken, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("patient: %d", rec.Code)
	}
}

func TestSigningPinEndpoints(t *testing.T) {
	e := newEnv(t)
	tok := e.staffToken(t, "dr@example.com", domain.RoleDoctor)
	pin := func(body string) int { return e.do(t, "PUT", "/api/v1/me/signing-pin", tok.AccessToken, body).Code }
	verify := func(p string) *http_ {
		rec := e.do(t, "POST", "/api/v1/me/signing-pin/verify", tok.AccessToken, `{"pin":"`+p+`"}`)
		return &http_{rec.Code, rec.Body.String(), rec.Header().Get("Retry-After")}
	}

	if r := verify("482915"); r.code != 409 || !strings.Contains(r.body, "signing_pin_not_set") {
		t.Fatalf("not set: %+v", r)
	}
	if c := pin(`{"new_pin":"111111","current_password":"correct-horse"}`); c != 422 {
		t.Fatalf("weak pin: %d", c)
	}
	if c := pin(`{"new_pin":"482915","current_password":"bad"}`); c != 403 {
		t.Fatalf("wrong password: %d", c)
	}
	if c := pin(`{"new_pin":"482915","current_password":"correct-horse"}`); c != 204 {
		t.Fatalf("set: %d", c)
	}
	r := verify("482915")
	if r.code != 200 || !strings.Contains(r.body, `"signing_token":"sgn_`) || !strings.Contains(r.body, `"expires_in":120`) {
		t.Fatalf("verify: %+v", r)
	}
	for i := 0; i < 5; i++ {
		if r := verify("000001"); r.code != 403 || !strings.Contains(r.body, "invalid_pin") {
			t.Fatalf("wrong pin: %+v", r)
		}
	}
	r = verify("482915")
	if r.code != 423 || !strings.Contains(r.body, "signing_locked") || !strings.Contains(r.body, "retry_after_seconds") || r.retry == "" {
		t.Fatalf("locked: %+v", r)
	}
	// Only signer roles.
	admin := e.staffToken(t, "admin@example.com", domain.RoleAdmin)
	if rec := e.do(t, "PUT", "/api/v1/me/signing-pin", admin.AccessToken, `{"new_pin":"482915","current_password":"correct-horse"}`); rec.Code != 403 {
		t.Fatalf("admin: %d", rec.Code)
	}
}

type http_ struct {
	code        int
	body, retry string
}

func TestActivityEndpoint(t *testing.T) {
	e := newEnv(t)
	tok := e.staffToken(t, "dr@example.com", domain.RoleDoctor)
	e.do(t, "POST", "/api/v1/auth/login", "", `{"email":"dr@example.com","password":"wrong-wrong"}`)
	rec := e.do(t, "GET", "/api/v1/me/security/activity?limit=1", tok.AccessToken, "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"sign_in_failed"`) || !strings.Contains(rec.Body.String(), `"latest_failed_alert":{`) {
		t.Fatalf("activity: %d %s", rec.Code, rec.Body)
	}
	for _, q := range []string{"limit=0", "limit=51", "limit=abc", "cursor=!!!"} {
		if rec := e.do(t, "GET", "/api/v1/me/security/activity?"+q, tok.AccessToken, ""); rec.Code != 422 {
			t.Errorf("%s: want 422, got %d", q, rec.Code)
		}
	}
}

func newReq(method, path, body string) *http.Request {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	return req
}

func serve(e *env, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	return rec
}
