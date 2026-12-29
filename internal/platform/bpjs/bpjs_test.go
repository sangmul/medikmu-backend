package bpjs

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// Vectors made with the reference lz-string library (compressToEncodedURIComponent).
const (
	lzInactive = "N4IgDgpgzhBOAuBDEAuUA7A9gaUQgrqiAAykCMATAMwAsArAGwDsAHAJzEgA0I6iAtshQgAIgFEA6gEkABAEEAcgHElAJTlSFU7iChJ4+KAAVocJKlABrTABMIRMjssR4cROgDm7ogBUpIuWx5bD8AMRAAXx4AC0RLbAgAG0QoCxBrOyIKJxc3T29hbDEAGTkAZRkpbQiaoA"
	lzActive   = "N4IgDgpgzhBOAuBDEAuUA7A9gaUQgrqiAAykCMATAMwAsArAGwDsAHAJzEgA0I6iAtshQgAIgFEA6gEkABAEEAcgHElAJTlSFU7iChJ4+KAAVocJKlABrTABMIRTj0sR4cROgDm7onOwAVKQAxEABfHgALREtsCAAbRCgLEGs7IgodZ1dYdy90ImwxABk5AGUZKW0QqqA"
)

func TestDecompressMatchesReferenceLibrary(t *testing.T) {
	big, err := os.ReadFile("testdata/big.lz")
	if err != nil {
		t.Fatal(err)
	}
	var want strings.Builder
	for i := 0; i < 400; i++ {
		fmt.Fprintf(&want, "x%d|", i)
	}
	for name, c := range map[string]struct{ in, want string }{
		"short":   {"BIUwNmD2Q", "Hello"},
		"empty":   {"Q", ""},
		"unicode": {"IY18ZkEa38MYgBAS4D-MKemgac0HlRQA", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaabbbbbbbbbbbbbbbbbbbbbbbbbbb éü 日本語"},
		"big":     {string(big), want.String()},
	} {
		got, err := decompressURI(c.in)
		if err != nil || got != c.want {
			t.Errorf("%s: %q, %v", name, got, err)
		}
	}
	for _, bad := range []string{"!!!!", "BIUw", "BIUwNmD2"} { // garbage must not panic or loop
		_, _ = decompressURI(bad)
	}
}

type fakeVClaim struct {
	t                  *testing.T
	consID, secret, uk string
	now                time.Time
	mode               string // ok-active | ok-inactive | notfound | bad-code | garbage | http500
	seenPath           string
}

func (f *fakeVClaim) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.seenPath = r.URL.Path
	stamp := r.Header.Get("X-timestamp")
	mac := hmac.New(sha256.New, []byte(f.secret))
	mac.Write([]byte(f.consID + "&" + stamp))
	if r.Header.Get("X-cons-id") != f.consID || r.Header.Get("user_key") != f.uk || r.Header.Get("X-signature") != base64.StdEncoding.EncodeToString(mac.Sum(nil)) || stamp != fmt.Sprint(f.now.Unix()) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	reply := func(code, msg string, resp any) {
		_ = json.NewEncoder(w).Encode(map[string]any{"metaData": map[string]any{"code": code, "message": msg}, "response": resp})
	}
	switch f.mode {
	case "http500":
		w.WriteHeader(500)
	case "notfound":
		reply("201", "Peserta tidak ditemukan", nil)
	case "bad-code":
		reply("500", "boom", nil)
	case "garbage":
		reply("200", "OK", "not base64 !!")
	default:
		lz := lzActive
		if f.mode == "ok-inactive" {
			lz = lzInactive
		}
		key := sha256.Sum256([]byte(f.consID + f.secret + stamp))
		pad := aes.BlockSize - len(lz)%aes.BlockSize
		plain := append([]byte(lz), []byte(strings.Repeat(string(rune(pad)), pad))...)
		block, _ := aes.NewCipher(key[:])
		out := make([]byte, len(plain))
		cipher.NewCBCEncrypter(block, key[:aes.BlockSize]).CryptBlocks(out, plain)
		reply("200", "OK", base64.StdEncoding.EncodeToString(out))
	}
}

func TestClientCheck(t *testing.T) {
	now := time.Date(2026, 12, 2, 17, 30, 0, 0, time.UTC) // 00:30 on the 3rd in WIB
	f := &fakeVClaim{t: t, consID: "12345", secret: "s3cret", uk: "userkey", now: now}
	srv := httptest.NewServer(f)
	defer srv.Close()
	c, err := New(Config{BaseURL: srv.URL + "/vclaim-rest/", ConsID: "12345", SecretKey: "s3cret", UserKey: "userkey"}, WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	const card = "0001234567890"
	for _, tc := range []struct {
		mode string
		want Result
		err  bool
	}{
		{"ok-active", Result{Found: true, Active: true, Text: "Aktif"}, false},
		{"ok-inactive", Result{Found: true, Active: false, Text: "Tidak aktif"}, false},
		{"notfound", Result{Found: false, Text: "Tidak ditemukan"}, false},
		{"bad-code", Result{}, true}, {"garbage", Result{}, true}, {"http500", Result{}, true},
	} {
		f.mode = tc.mode
		got, err := c.Check(context.Background(), card)
		if got != tc.want || (err != nil) != tc.err || (err != nil && !errors.Is(err, ErrUnavailable)) {
			t.Errorf("%s: %+v, %v", tc.mode, got, err)
		}
		if err != nil && strings.Contains(err.Error(), card) {
			t.Errorf("%s: the error carries the card number: %v", tc.mode, err)
		}
	}
	if f.seenPath != "/vclaim-rest/Peserta/nokartu/"+card+"/tglSEP/2026-12-03" {
		t.Errorf("path (the date is the WIB day): %s", f.seenPath)
	}
	// A malformed number never reaches BPJS.
	f.seenPath = ""
	if r, err := c.Check(context.Background(), "12ab"); err != nil || r.Found || f.seenPath != "" {
		t.Errorf("malformed number: %+v %v path %q", r, err, f.seenPath)
	}
	// Wrong credentials are an unavailable service, and the transport error (which holds the URL) is not wrapped.
	bad, _ := New(Config{BaseURL: srv.URL, ConsID: "12345", SecretKey: "wrong", UserKey: "userkey"}, WithClock(func() time.Time { return now }))
	f.mode = "ok-active"
	if _, err := bad.Check(context.Background(), card); !errors.Is(err, ErrUnavailable) {
		t.Errorf("bad signature: %v", err)
	}
	srv.Close()
	if _, err := c.Check(context.Background(), card); !errors.Is(err, ErrUnavailable) || strings.Contains(err.Error(), card) {
		t.Errorf("server down: %v", err)
	}
}

func TestNewValidatesConfig(t *testing.T) {
	for _, cfg := range []Config{{}, {BaseURL: "https://x", ConsID: "a", SecretKey: "b"}, {BaseURL: "ftp://x", ConsID: "a", SecretKey: "b", UserKey: "c"}} {
		if _, err := New(cfg); err == nil {
			t.Errorf("accepted %+v", cfg)
		}
	}
}
