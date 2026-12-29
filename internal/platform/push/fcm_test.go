package push

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func testCreds(t *testing.T, tokenURI string) ([]byte, *rsa.PublicKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	pemKey := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	b, _ := json.Marshal(map[string]string{"project_id": "demo", "client_email": "svc@demo.iam", "private_key": string(pemKey), "token_uri": tokenURI})
	return b, &key.PublicKey
}

func TestFCM_SendsWithOAuthTokenAndCachesIt(t *testing.T) {
	var pub *rsa.PublicKey
	var oauthCalls atomic.Int32
	var sent map[string]any
	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		oauthCalls.Add(1)
		_ = r.ParseForm()
		parts := strings.Split(r.Form.Get("assertion"), ".")
		if len(parts) != 3 {
			t.Errorf("assertion is not a JWT")
			return
		}
		sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
		sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], sig); err != nil {
			t.Errorf("JWT signature: %v", err)
		}
		claims, _ := base64.RawURLEncoding.DecodeString(parts[1])
		if !strings.Contains(string(claims), "firebase.messaging") || !strings.Contains(string(claims), "svc@demo.iam") {
			t.Errorf("claims: %s", claims)
		}
		_, _ = io.WriteString(w, `{"access_token":"at-1","expires_in":3600}`)
	})
	mux.HandleFunc("/send", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer at-1" {
			t.Errorf("auth header: %q", r.Header.Get("Authorization"))
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &sent)
		_, _ = io.WriteString(w, `{"name":"projects/demo/messages/1"}`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	creds, key := testCreds(t, srv.URL+"/token")
	pub = key
	f, err := NewFCM(creds, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	f.sendURL = srv.URL + "/send"
	for i := 0; i < 2; i++ {
		if err := f.Send(t.Context(), Message{Token: "tok", Title: "Hasil lab sudah tersedia", Data: map[string]string{"kind": "lab"}}); err != nil {
			t.Fatal(err)
		}
	}
	if oauthCalls.Load() != 1 {
		t.Fatalf("the OAuth token must be cached, got %d exchanges", oauthCalls.Load())
	}
	m := sent["message"].(map[string]any)
	if m["token"] != "tok" || m["notification"].(map[string]any)["title"] != "Hasil lab sudah tersedia" || m["data"].(map[string]any)["kind"] != "lab" {
		t.Fatalf("payload: %v", sent)
	}
}

func TestFCM_UnregisteredToken(t *testing.T) {
	for name, body := range map[string]string{
		"error code": `{"error":{"status":"NOT_FOUND","details":[{"errorCode":"UNREGISTERED"}]}}`,
		"status":     `{"error":{"status":"NOT_FOUND"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("/token", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"access_token":"a","expires_in":3600}`)
			})
			mux.HandleFunc("/send", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(404); _, _ = io.WriteString(w, body) })
			srv := httptest.NewServer(mux)
			defer srv.Close()
			creds, _ := testCreds(t, srv.URL+"/token")
			f, _ := NewFCM(creds, srv.Client())
			f.sendURL = srv.URL + "/send"
			if err := f.Send(t.Context(), Message{Token: "gone"}); !errors.Is(err, ErrUnregistered) {
				t.Fatalf("want ErrUnregistered, got %v", err)
			}
		})
	}
}

func TestFCM_ErrorsNeverContainTheToken(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"access_token":"a","expires_in":3600}`)
	})
	mux.HandleFunc("/send", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(500)
		_, _ = io.WriteString(w, `secret-device-token`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	creds, _ := testCreds(t, srv.URL+"/token")
	f, _ := NewFCM(creds, srv.Client())
	f.sendURL = srv.URL + "/send"
	err := f.Send(t.Context(), Message{Token: "secret-device-token"})
	if err == nil || strings.Contains(err.Error(), "secret-device-token") {
		t.Fatalf("error must exist and not carry the token or response body: %v", err)
	}
}

func TestNewFCM_RejectsBadCredentials(t *testing.T) {
	for name, in := range map[string]string{"not json": "x", "missing fields": `{"project_id":"p"}`, "bad key": `{"project_id":"p","client_email":"e","private_key":"nope"}`} {
		if _, err := NewFCM([]byte(in), nil); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}
