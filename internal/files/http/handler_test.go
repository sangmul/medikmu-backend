package fileshttp_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/files/filestest"
	fileshttp "github.com/sangmul/medikmu-backend/internal/files/http"
	"github.com/sangmul/medikmu-backend/internal/files/service"
	"github.com/sangmul/medikmu-backend/internal/platform/audit"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/platform/objstore"
)

var pngBytes = append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n'}, bytes.Repeat([]byte{7}, 100)...)

type env struct {
	srv   *httptest.Server
	audit *audit.Memory
}

// newEnv serves the files API and the local object store on one server, like the real app in development.
func newEnv(t *testing.T) *env {
	t.Helper()
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	local, err := objstore.NewLocal(t.TempDir(), srv.URL, []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	verify := func(tok string) (authctx.Principal, error) {
		if strings.HasPrefix(tok, "tok:") {
			return authctx.Principal{UserID: strings.TrimPrefix(tok, "tok:")}, nil
		}
		return authctx.Principal{}, errors.New("bad token")
	}
	au := &audit.Memory{}
	svc := service.New(filestest.NewMemStore(time.Now), local, au)
	h := httpx.NewRouter(config.Config{}, fileshttp.New(svc, verify).Mount, local.Mount)
	mux.Handle("/", h)
	return &env{srv: srv, audit: au}
}

// response is the part of an http.Response the tests look at (the body is read and closed by do).
type response struct {
	StatusCode int
	Header     http.Header
}

func (e *env) do(t *testing.T, method, path, token string, body any) (response, []byte) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequestWithContext(context.Background(), method, e.srv.URL+path, rd)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return response{StatusCode: resp.StatusCode, Header: resp.Header}, b
}

type fileResp struct {
	ID       string `json:"id"`
	Status   string `json:"status"`
	FileName string `json:"file_name"`
	Upload   *struct {
		Method  string            `json:"method"`
		URL     string            `json:"url"`
		Headers map[string]string `json:"headers"`
	} `json:"upload"`
	Download *struct {
		URL string `json:"url"`
	} `json:"download"`
}

func declareBody(purpose, ct string, data []byte) map[string]any {
	sum := sha256.Sum256(data)
	return map[string]any{"purpose": purpose, "file_name": "foto.png", "content_type": ct, "size_bytes": len(data), "sha256": hex.EncodeToString(sum[:])}
}

func errCode(b []byte) string {
	var e struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(b, &e)
	return e.Error.Code
}

func TestFullUploadAndDownloadFlow(t *testing.T) {
	e := newEnv(t)
	resp, body := e.do(t, "POST", "/api/v1/files", "tok:alice", declareBody("medical_document", "image/png", pngBytes))
	if resp.StatusCode != 201 || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("declare: %d %s", resp.StatusCode, body)
	}
	var f fileResp
	_ = json.Unmarshal(body, &f)
	if f.Status != "pending" || f.Upload == nil || f.Upload.Method != "PUT" {
		t.Fatalf("declare body: %s", body)
	}

	// complete before uploading
	if resp, body := e.do(t, "POST", "/api/v1/files/"+f.ID+"/complete", "tok:alice", nil); resp.StatusCode != 409 || errCode(body) != "file_not_uploaded" {
		t.Fatalf("complete early: %d %s", resp.StatusCode, body)
	}

	// the client PUTs straight to storage with exactly the given headers
	req, _ := http.NewRequestWithContext(context.Background(), f.Upload.Method, f.Upload.URL, bytes.NewReader(pngBytes))
	for k, v := range f.Upload.Headers {
		req.Header.Set(k, v)
	}
	put, err := http.DefaultClient.Do(req)
	if err != nil || put.StatusCode != 200 {
		t.Fatalf("put: %v %v", err, put)
	}
	_ = put.Body.Close()

	resp, body = e.do(t, "POST", "/api/v1/files/"+f.ID+"/complete", "tok:alice", nil)
	if resp.StatusCode != 200 || !strings.Contains(string(body), `"status":"ready"`) {
		t.Fatalf("complete: %d %s", resp.StatusCode, body)
	}

	// another user gets 404; the owner gets a working URL, and the download is audited
	if resp, body := e.do(t, "GET", "/api/v1/files/"+f.ID, "tok:bob", nil); resp.StatusCode != 404 || errCode(body) != "file_not_found" {
		t.Fatalf("other user: %d %s", resp.StatusCode, body)
	}
	resp, body = e.do(t, "GET", "/api/v1/files/"+f.ID+"?disposition=attachment", "tok:alice", nil)
	if resp.StatusCode != 200 || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("get: %d %s", resp.StatusCode, body)
	}
	var g fileResp
	_ = json.Unmarshal(body, &g)
	dl, err := http.Get(g.Download.URL) //nolint:gosec,noctx // test server
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dl.Body.Close() }()
	got, _ := io.ReadAll(dl.Body)
	if dl.StatusCode != 200 || !bytes.Equal(got, pngBytes) || !strings.HasPrefix(dl.Header.Get("Content-Disposition"), "attachment;") {
		t.Fatalf("download: %d %d bytes %v", dl.StatusCode, len(got), dl.Header)
	}
	if len(e.audit.Entries) != 1 || e.audit.Entries[0].Action != "file.download" {
		t.Fatalf("audit: %+v", e.audit.Entries)
	}

	// delete: the other user cannot, the owner can
	if resp, _ := e.do(t, "DELETE", "/api/v1/files/"+f.ID, "tok:bob", nil); resp.StatusCode != 404 {
		t.Fatalf("other user delete: %d", resp.StatusCode)
	}
	if resp, _ := e.do(t, "DELETE", "/api/v1/files/"+f.ID, "tok:alice", nil); resp.StatusCode != 204 {
		t.Fatalf("delete: %d", resp.StatusCode)
	}
	if resp, _ := e.do(t, "GET", "/api/v1/files/"+f.ID, "tok:alice", nil); resp.StatusCode != 404 {
		t.Fatalf("after delete: %d", resp.StatusCode)
	}
}

func TestDeclareErrorsAndAuth(t *testing.T) {
	e := newEnv(t)
	if resp, _ := e.do(t, "POST", "/api/v1/files", "", declareBody("avatar", "image/png", pngBytes)); resp.StatusCode != 401 {
		t.Errorf("anonymous: %d", resp.StatusCode)
	}
	if resp, body := e.do(t, "POST", "/api/v1/files", "tok:a", declareBody("avatar", "application/pdf", pngBytes)); resp.StatusCode != 415 || errCode(body) != "unsupported_media_type" {
		t.Errorf("type: %d %s", resp.StatusCode, body)
	}
	huge := declareBody("avatar", "image/png", pngBytes)
	huge["size_bytes"] = 6 << 20
	if resp, body := e.do(t, "POST", "/api/v1/files", "tok:a", huge); resp.StatusCode != 413 || errCode(body) != "file_too_large" {
		t.Errorf("size: %d %s", resp.StatusCode, body)
	}
	bad := declareBody("nope", "image/png", pngBytes)
	if resp, body := e.do(t, "POST", "/api/v1/files", "tok:a", bad); resp.StatusCode != 422 || !strings.Contains(string(body), `"purpose"`) {
		t.Errorf("validation: %d %s", resp.StatusCode, body)
	}
	if resp, _ := e.do(t, "GET", "/api/v1/files/not-a-uuid", "tok:a", nil); resp.StatusCode != 404 {
		t.Errorf("bad id: %d", resp.StatusCode)
	}
}

func TestDeclareIsRateLimitedPerUser(t *testing.T) {
	e := newEnv(t)
	var limited bool
	for range 70 {
		resp, _ := e.do(t, "POST", "/api/v1/files", "tok:spammer", declareBody("avatar", "image/png", pngBytes))
		if resp.StatusCode == 429 {
			limited = resp.Header.Get("Retry-After") != ""
			break
		}
	}
	if !limited {
		t.Fatal("want 429 with Retry-After after 60 declarations")
	}
	if resp, _ := e.do(t, "POST", "/api/v1/files", "tok:other", declareBody("avatar", "image/png", pngBytes)); resp.StatusCode != 201 {
		t.Fatalf("limit is per user: %d", resp.StatusCode)
	}
}

func TestUploadWithWrongBytesIsRefusedByStorage(t *testing.T) {
	e := newEnv(t)
	_, body := e.do(t, "POST", "/api/v1/files", "tok:alice", declareBody("avatar", "image/png", pngBytes))
	var f fileResp
	_ = json.Unmarshal(body, &f)
	other := append([]byte{}, pngBytes...)
	other[20] ^= 0xFF // same size and type, different bytes
	req, _ := http.NewRequestWithContext(context.Background(), "PUT", f.Upload.URL, bytes.NewReader(other))
	for k, v := range f.Upload.Headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 400 {
		t.Fatalf("checksum mismatch must be refused by storage, got %d", resp.StatusCode)
	}
	if resp, body := e.do(t, "POST", "/api/v1/files/"+f.ID+"/complete", "tok:alice", nil); resp.StatusCode != 409 {
		t.Fatalf("nothing stored: %d %s", resp.StatusCode, body)
	}
}
