package authhttp_test

import (
	"encoding/json"
	"net/http"
	"regexp"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/auth/authtest"
	authhttp "github.com/sangmul/medikmu-backend/internal/auth/http"
	"github.com/sangmul/medikmu-backend/internal/auth/service"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/sms"
)

type phoneEnv struct {
	*env
	sms     *sms.Memory
	avatars authtest.FakeAvatars
}

func newPhoneEnv(t *testing.T, withSMS bool) *phoneEnv {
	t.Helper()
	st := authtest.NewMemStore()
	pe := &phoneEnv{sms: &sms.Memory{}, avatars: authtest.FakeAvatars{Owned: map[string]string{}}}
	cfg := service.Config{
		JWTSecret: []byte("test-secret-test-secret-test-secret-123"),
		AccessTTL: 15 * time.Minute, RefreshTTL: time.Hour, MailSync: true, Avatars: pe.avatars,
	}
	if withSMS {
		cfg.SMS = pe.sms
	}
	svc, err := service.New(st, cfg)
	if err != nil {
		t.Fatal(err)
	}
	h := authhttp.New(svc, authhttp.WithSecurity(svc))
	pe.env = &env{srv: httpx.NewRouter(config.Config{}, h.Mount), store: st, svc: svc}
	return pe
}

var smsCodeRe = regexp.MustCompile(`\b(\d{6})\b`)

func (pe *phoneEnv) code(t *testing.T) string {
	t.Helper()
	msgs := pe.sms.Messages()
	if len(msgs) == 0 {
		t.Fatal("no sms")
	}
	return smsCodeRe.FindString(msgs[len(msgs)-1].Body)
}

func asMap(t *testing.T, body []byte) map[string]any {
	t.Helper()
	m := map[string]any{}
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("decode %q: %v", body, err)
	}
	return m
}

func TestPhoneFlowOverHTTP(t *testing.T) {
	pe := newPhoneEnv(t, true)

	rec := pe.do(t, "POST", "/api/v1/auth/otp/request", "", `{"phone":"0812-3344-5566","purpose":"sign_in"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("request: %d %s", rec.Code, rec.Body)
	}
	sent := asMap(t, rec.Body.Bytes())
	if sent["sent"] != true || sent["channel"] != "sms" || sent["expires_in"] != float64(300) || sent["resend_after"] != float64(60) || sent["otp_id"] == "" {
		t.Fatalf("sent body: %v", sent)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("OTP responses must not be cached")
	}
	otpID := sent["otp_id"].(string)

	// The same phone again right away is limited.
	if rec := pe.do(t, "POST", "/api/v1/auth/otp/request", "", `{"phone":"081233445566","purpose":"sign_in"}`); rec.Code != http.StatusTooManyRequests || errCode(t, rec) != "rate_limited" || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("cooldown: %d %s", rec.Code, rec.Body)
	}

	if rec := pe.do(t, "POST", "/api/v1/auth/otp/verify", "", `{"otp_id":"`+otpID+`","code":"000000"}`); rec.Code != http.StatusBadRequest || errCode(t, rec) != "otp_invalid" {
		if pe.code(t) != "000000" { // the random code could be 000000
			t.Fatalf("wrong code: %d %s", rec.Code, rec.Body)
		}
	}
	rec = pe.do(t, "POST", "/api/v1/auth/otp/verify", "", `{"otp_id":"`+otpID+`","code":"`+pe.code(t)+`"}`)
	reg := asMap(t, rec.Body.Bytes())
	if rec.Code != http.StatusOK || reg["is_new_account"] != true || reg["phone"] != "+6281233445566" || reg["expires_in"] != float64(900) {
		t.Fatalf("verify: %d %s", rec.Code, rec.Body)
	}

	rec = pe.do(t, "POST", "/api/v1/auth/register-phone", "", `{"registration_token":"`+reg["registration_token"].(string)+`","full_name":"Siti","consent":false}`)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("no consent: %d %s", rec.Code, rec.Body)
	}
	rec = pe.do(t, "POST", "/api/v1/auth/register-phone", "", `{"registration_token":"`+reg["registration_token"].(string)+`","full_name":"Siti","consent":true}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("register: %d %s", rec.Code, rec.Body)
	}
	if body := asMap(t, rec.Body.Bytes()); body["is_new_account"] != true || body["access_token"] == "" {
		t.Fatalf("register body: %v", body)
	}
	tok := decodePair(t, rec).AccessToken
	if rec := pe.do(t, "POST", "/api/v1/auth/register-phone", "", `{"registration_token":"`+reg["registration_token"].(string)+`","full_name":"Siti","consent":true}`); rec.Code != http.StatusBadRequest || errCode(t, rec) != "registration_token_invalid" {
		t.Fatalf("token reuse: %d %s", rec.Code, rec.Body)
	}

	me := asMap(t, pe.do(t, "GET", "/api/v1/me", tok, "").Body.Bytes())
	if me["email"] != nil || me["has_password"] != false || me["phone_verified"] != true || me["locale"] != "id" || me["avatar_url"] != nil || me["created_at"] == "" {
		t.Fatalf("me: %v", me)
	}
	// Setting a first password needs no current one.
	if rec := pe.do(t, "POST", "/api/v1/auth/change-password", tok, `{"new_password":"a-brand-new-passphrase"}`); rec.Code != http.StatusNoContent {
		t.Fatalf("set password: %d %s", rec.Code, rec.Body)
	}
	if me := asMap(t, pe.do(t, "GET", "/api/v1/me", tok, "").Body.Bytes()); me["has_password"] != true {
		t.Fatalf("has_password after set: %v", me)
	}
}

func TestPhoneEndpointsWithoutSMSProvider(t *testing.T) {
	pe := newPhoneEnv(t, false)
	for _, c := range []struct{ path, body string }{
		{"/api/v1/auth/otp/request", `{"phone":"081233445566","purpose":"sign_in"}`},
		{"/api/v1/auth/forgot-password", `{"phone":"081233445566"}`},
	} {
		if rec := pe.do(t, "POST", c.path, "", c.body); rec.Code != http.StatusServiceUnavailable || errCode(t, rec) != "sms_unavailable" {
			t.Fatalf("%s: %d %s", c.path, rec.Code, rec.Body)
		}
	}
	// E-mail keeps working, and now says sent:true as well.
	pe.do(t, "POST", "/api/v1/auth/register", "", registerBody)
	rec := pe.do(t, "POST", "/api/v1/auth/forgot-password", "", `{"email":"budi@example.com"}`)
	if body := asMap(t, rec.Body.Bytes()); rec.Code != http.StatusAccepted || body["sent"] != true || body["message"] == nil {
		t.Fatalf("email forgot: %d %s", rec.Code, rec.Body)
	}
}

func TestForgotPasswordNeedsExactlyOneTarget(t *testing.T) {
	pe := newPhoneEnv(t, true)
	for _, body := range []string{`{}`, `{"email":"a@example.com","phone":"081233445566"}`} {
		if rec := pe.do(t, "POST", "/api/v1/auth/forgot-password", "", body); rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s: %d %s", body, rec.Code, rec.Body)
		}
	}
	rec := pe.do(t, "POST", "/api/v1/auth/forgot-password", "", `{"phone":"081233445566"}`)
	if body := asMap(t, rec.Body.Bytes()); rec.Code != http.StatusAccepted || body["channel"] != "sms" || body["otp_id"] == "" {
		t.Fatalf("phone forgot: %d %s", rec.Code, rec.Body)
	}
}

func TestVerifyProfilePhoneOverHTTP(t *testing.T) {
	pe := newPhoneEnv(t, true)
	tok := decodePair(t, pe.do(t, "POST", "/api/v1/auth/register", "", registerBody)).AccessToken

	if rec := pe.do(t, "POST", "/api/v1/me/phone/verify", "", `{}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", rec.Code)
	}
	if rec := pe.do(t, "POST", "/api/v1/me/phone/verify", tok, `{}`); rec.Code != http.StatusConflict || errCode(t, rec) != "phone_missing" {
		t.Fatalf("no phone: %d %s", rec.Code, rec.Body)
	}
	pe.do(t, "PUT", "/api/v1/me/profile", tok, `{"full_name":"Budi","phone":"081233445566"}`)
	rec := pe.do(t, "POST", "/api/v1/me/phone/verify", tok, `{}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("start: %d %s", rec.Code, rec.Body)
	}
	otpID := asMap(t, rec.Body.Bytes())["otp_id"].(string)
	body := `{"otp_id":"` + otpID + `","code":"` + pe.code(t) + `"}`
	if rec := pe.do(t, "POST", "/api/v1/auth/otp/verify", "", body); rec.Code != http.StatusUnauthorized {
		t.Fatalf("verify without bearer: %d %s", rec.Code, rec.Body)
	}
	rec = pe.do(t, "POST", "/api/v1/auth/otp/verify", tok, body)
	if got := asMap(t, rec.Body.Bytes()); rec.Code != http.StatusOK || got["phone_verified"] != true {
		t.Fatalf("verify: %d %s", rec.Code, rec.Body)
	}
	if rec := pe.do(t, "POST", "/api/v1/me/phone/verify", tok, `{}`); rec.Code != http.StatusConflict || errCode(t, rec) != "phone_already_verified" {
		t.Fatalf("again: %d %s", rec.Code, rec.Body)
	}
	if rec := pe.do(t, "POST", "/api/v1/auth/otp/request", tok, `{"phone":"0812","purpose":"verify_phone"}`); rec.Code != http.StatusConflict {
		t.Fatalf("otp/request verify_phone: %d %s", rec.Code, rec.Body)
	}
	if rec := pe.do(t, "POST", "/api/v1/auth/otp/request", "", `{"phone":"0812","purpose":"verify_phone"}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("otp/request verify_phone without token: %d", rec.Code)
	}
}

func TestProfileAvatarAndLocale(t *testing.T) {
	pe := newPhoneEnv(t, true)
	tok := decodePair(t, pe.do(t, "POST", "/api/v1/auth/register", "", registerBody)).AccessToken
	uid := asMap(t, pe.do(t, "GET", "/api/v1/me", tok, "").Body.Bytes())["id"].(string)
	file := "11111111-1111-4111-8111-111111111111"
	pe.avatars.Owned[file] = uid

	rec := pe.do(t, "PUT", "/api/v1/me/profile", tok, `{"full_name":"Budi","avatar_file_id":"`+file+`","locale":"en"}`)
	me := asMap(t, rec.Body.Bytes())
	if rec.Code != http.StatusOK || me["avatar_file_id"] != file || me["avatar_url"] != "https://files.test/"+file || me["locale"] != "en" {
		t.Fatalf("set: %d %s", rec.Code, rec.Body)
	}
	// Omitted keeps.
	me = asMap(t, pe.do(t, "PUT", "/api/v1/me/profile", tok, `{"full_name":"Budi B"}`).Body.Bytes())
	if me["avatar_file_id"] != file || me["locale"] != "en" {
		t.Fatalf("omit: %v", me)
	}
	for _, c := range []struct {
		body string
		code int
	}{
		{`{"full_name":"B","avatar_file_id":"22222222-2222-4222-8222-222222222222"}`, http.StatusNotFound},
		{`{"full_name":"B","avatar_file_id":"nope"}`, http.StatusUnprocessableEntity},
		{`{"full_name":"B","avatar_file_id":5}`, http.StatusUnprocessableEntity},
		{`{"full_name":"B","locale":"fr"}`, http.StatusUnprocessableEntity},
		{`{"full_name":"B","unknown":1}`, http.StatusBadRequest},
	} {
		if rec := pe.do(t, "PUT", "/api/v1/me/profile", tok, c.body); rec.Code != c.code {
			t.Fatalf("%s: %d %s", c.body, rec.Code, rec.Body)
		}
	}
	// null removes.
	me = asMap(t, pe.do(t, "PUT", "/api/v1/me/profile", tok, `{"full_name":"Budi B","avatar_file_id":null}`).Body.Bytes())
	if me["avatar_file_id"] != nil || me["avatar_url"] != nil {
		t.Fatalf("null: %v", me)
	}
}

func TestBPJSSignInIsReserved(t *testing.T) {
	pe := newPhoneEnv(t, false)
	if rec := pe.do(t, "POST", "/api/v1/auth/bpjs", "", `{}`); rec.Code != http.StatusNotImplemented || errCode(t, rec) != "not_implemented" {
		t.Fatalf("bpjs: %d %s", rec.Code, rec.Body)
	}
}
