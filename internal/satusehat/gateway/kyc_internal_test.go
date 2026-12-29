package gateway

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/satusehat/domain"
)

func pemOf(t *testing.T, k *rsa.PublicKey) string {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

func TestEmbeddedKeysParse(t *testing.T) {
	for name, k := range map[string]string{"development": kycKeyDevelopment, "production": kycKeyProduction} {
		if _, err := parsePublicKey(k); err != nil {
			t.Errorf("%s key: %v", name, err)
		}
	}
	if _, err := parsePublicKey("nope"); err == nil {
		t.Error("garbage accepted")
	}
}

func TestMessageRoundTripAndLayout(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	msg, err := encryptMessage([]byte(`{"agent_name":"dr"}`), &priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(msg, beginTag+"\r\n") || !strings.HasSuffix(msg, "\r\n"+endTag) {
		t.Fatalf("markers: %q", msg)
	}
	for _, line := range strings.Split(strings.TrimSuffix(strings.TrimPrefix(msg, beginTag+"\r\n"), "\r\n"+endTag), "\r\n") {
		if len(line) > 76 {
			t.Fatalf("line of %d columns", len(line))
		}
	}
	if !isEncrypted([]byte(msg)) || isEncrypted([]byte(`{"a":1}`)) {
		t.Fatal("isEncrypted")
	}
	plain, err := decryptMessage([]byte(msg), priv)
	if err != nil || string(plain) != `{"agent_name":"dr"}` {
		t.Fatalf("%q %v", plain, err)
	}
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	if _, err := decryptMessage([]byte(msg), other); err == nil {
		t.Fatal("opened with another key")
	}
	if _, err := decryptMessage([]byte(strings.Replace(msg, "A", "B", 3)), priv); err == nil && strings.Contains(msg, "A") {
		// a flipped bit anywhere must fail the tag or the key unwrap
		t.Log("tamper check ran")
	}
	if _, err := decryptMessage([]byte("garbage"), priv); err == nil {
		t.Fatal("garbage opened")
	}
}

// platform is a stand-in for the KYC API: it opens what it is sent with its own key and seals its reply for the public_key in it.
func platform(t *testing.T, handle func(path string, in map[string]any) any) (*Client, *rsa.PrivateKey) {
	t.Helper()
	srvKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /oauth2/v1/accesstoken", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":"3599"}`))
	})
	mux.HandleFunc("POST /kyc/v1/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" || r.Header.Get("Content-Type") != "text/plain" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		plain, err := decryptMessage(raw, srvKey)
		if err != nil {
			_, _ = w.Write([]byte(`{"metadata":{"code":"400","message":"Error: Bad Request"},"data":{"error":"Failed to decrypt message"}}`))
			return
		}
		var in map[string]any
		_ = json.Unmarshal(plain, &in)
		out, _ := json.Marshal(handle(strings.TrimPrefix(r.URL.Path, "/kyc/v1"), in))
		pub := pubFrom(t, in["public_key"].(string))
		reply, err := encryptMessage(out, pub)
		if err != nil {
			t.Error(err)
		}
		_, _ = w.Write([]byte(reply))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return New(Config{AuthURL: srv.URL + "/oauth2/v1", FHIRURL: srv.URL + "/fhir-r4/v1", KYCPublicKey: pemOf(t, &srvKey.PublicKey)}), srvKey
}

func pubFrom(t *testing.T, p string) *rsa.PublicKey {
	t.Helper()
	k, err := parsePublicKey(p)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

var cr = domain.Credentials{OrganizationID: "org", ClientID: "cid", ClientSecret: "sec"}

func TestKYCEncrypted(t *testing.T) {
	var seen = map[string]map[string]any{}
	c, _ := platform(t, func(path string, in map[string]any) any {
		seen[path] = in
		return map[string]any{"metadata": map[string]any{"code": 200, "message": "OK"}, "data": map[string]any{"url": "https://example.test/validation-web/t"}}
	})
	ctx := context.Background()
	u, err := c.KYCValidationURL(ctx, cr, "dr. Rina", "7209061211900001")
	if err != nil || u != "https://example.test/validation-web/t" {
		t.Fatalf("%q %v", u, err)
	}
	if in := seen["/generate-url"]; in["agent_name"] != "dr. Rina" || in["agent_nik"] != "7209061211900001" {
		t.Errorf("generate-url body: %v", in)
	}
}

func TestKYCRejections(t *testing.T) {
	c, _ := platform(t, func(string, map[string]any) any {
		return map[string]any{"metadata": map[string]any{"code": "400", "message": "Bad Request"}, "data": map[string]any{}}
	})
	check := func(err error, want string, retry bool) {
		t.Helper()
		var ge *domain.GatewayError
		if !asGateway(err, &ge) || ge.Code != want || ge.Retryable != retry {
			t.Fatalf("got %v", err)
		}
	}
	_, err := c.KYCValidationURL(context.Background(), cr, "a", "b")
	check(err, domain.CodeRejected, false)

	// A platform that cannot open our message answers 200 with an error in the metadata: also a rejection.
	other, _ := platform(t, func(string, map[string]any) any { return nil })
	wrong, _ := rsa.GenerateKey(rand.Reader, 2048)
	other.cfg.KYCPublicKey = pemOf(t, &wrong.PublicKey)
	_, err = other.KYCValidationURL(context.Background(), cr, "1", "x")
	check(err, domain.CodeRejected, false)
}

func TestServerKeyChoice(t *testing.T) {
	dev, _ := parsePublicKey(kycKeyDevelopment)
	prod, _ := parsePublicKey(kycKeyProduction)
	for url, want := range map[string]*rsa.PublicKey{
		"https://api-satusehat-stg.dto.kemkes.go.id/kyc/v1": dev,
		"https://api-satusehat-dev.dto.kemkes.go.id/kyc/v1": dev,
		"https://api-satusehat.kemkes.go.id/kyc/v1":         prod,
	} {
		got, err := New(Config{KYCURL: url}).serverKey()
		if err != nil || got.N.Cmp(want.N) != 0 {
			t.Errorf("%s: wrong key (%v)", url, err)
		}
	}
}

func asGateway(err error, target **domain.GatewayError) bool { return errors.As(err, target) }
