package objstore_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/objstore"
)

// The expected URL is the example from AWS's SigV4 query-string documentation; the signature is theirs.
func TestS3PresignMatchesAWSDocumentationVector(t *testing.T) {
	s, err := objstore.NewS3(objstore.S3Config{
		Endpoint: "https://s3.amazonaws.com", Bucket: "examplebucket", Region: "us-east-1", VirtualHosted: true,
		AccessKey: "AKIAIOSFODNN7EXAMPLE", SecretKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)
	got := objstore.PresignForTest(s, "GET", "test.txt", now, 24*time.Hour)
	const want = "https://examplebucket.s3.amazonaws.com/test.txt?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%2F20130524%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Date=20130524T000000Z&X-Amz-Expires=86400&X-Amz-SignedHeaders=host&X-Amz-Signature=aeeed9bbccd4d02ee5c0109b86d86835f995330da4c265957d157751f604d404"
	if got != want {
		t.Fatalf("signature differs from the AWS documentation example:\n got %s\nwant %s", got, want)
	}
}

func TestS3SignUploadBindsTypeAndChecksum(t *testing.T) {
	s, _ := objstore.NewS3(objstore.S3Config{Endpoint: "http://minio:9000", PublicEndpoint: "https://files.example.com", Bucket: "b", AccessKey: "k", SecretKey: "s"})
	sum := sha256.Sum256([]byte("hello"))
	up, err := s.SignUpload(objstore.UploadSpec{Key: "f/abc", ContentType: "image/png", SHA256Hex: hex.EncodeToString(sum[:]), MaxSize: 10}, 5*time.Minute, time.Unix(1_700_000_000, 0))
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(up.URL)
	if u.Host != "files.example.com" || u.Path != "/b/f/abc" {
		t.Fatalf("public path-style URL expected: %s", up.URL)
	}
	if got := u.Query().Get("X-Amz-SignedHeaders"); got != "content-type;host;x-amz-checksum-sha256" {
		t.Fatalf("signed headers: %s", got)
	}
	if up.Headers["Content-Type"] != "image/png" || up.Headers["x-amz-checksum-sha256"] == "" || up.Method != "PUT" || !up.ExpiresAt.Equal(time.Unix(1_700_000_300, 0).UTC()) {
		t.Fatalf("headers/expiry: %+v", up)
	}
	if _, err := s.SignUpload(objstore.UploadSpec{Key: "f/abc", ContentType: "image/png", SHA256Hex: "zz"}, time.Minute, time.Now()); err == nil {
		t.Fatal("bad checksum accepted")
	}
}

func TestS3ServerSideCalls(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("X-Amz-Signature") == "" {
			t.Error("server-side calls must be signed")
		}
		if strings.HasSuffix(r.URL.Path, "missing") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		switch r.Method {
		case http.MethodHead:
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Content-Length", "5")
		case http.MethodGet:
			if r.Header.Get("Range") != "bytes=0-3" {
				t.Errorf("range %q", r.Header.Get("Range"))
			}
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, "\x89PNG")
		case http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()
	s, _ := objstore.NewS3(objstore.S3Config{Endpoint: srv.URL, Bucket: "bkt", AccessKey: "k", SecretKey: "s"})
	ctx := context.Background()

	if _, err := s.Stat(ctx, "f/missing"); !errors.Is(err, objstore.ErrNotFound) {
		t.Fatalf("missing stat: %v", err)
	}
	info, err := s.Stat(ctx, "f/there")
	if err != nil || info.Size != 5 || info.ContentType != "image/png" {
		t.Fatalf("stat: %v %+v", err, info)
	}
	head, err := s.Head(ctx, "f/there", 4)
	if err != nil || !bytes.Equal(head, []byte("\x89PNG")) {
		t.Fatalf("head: %v %q", err, head)
	}
	if err := s.Delete(ctx, "f/there"); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "f/missing"); err != nil {
		t.Fatalf("deleting a missing object is fine: %v", err)
	}
}

func newLocal(t *testing.T) *objstore.Local {
	t.Helper()
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	l, err := objstore.NewLocal(t.TempDir(), srv.URL, []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	l.Mount(mux)
	return l
}

// result is what the tests inspect of a response (doReq closes the body).
type result struct {
	StatusCode int
	Header     http.Header
}

func doReq(t *testing.T, method, rawURL string, headers map[string]string, body []byte) result {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, rawURL, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return result{StatusCode: resp.StatusCode, Header: resp.Header}
}

func TestLocalRoundTripAndGuards(t *testing.T) {
	l := newLocal(t)
	ctx := context.Background()
	body := []byte("%PDF-1.7 hello")
	sum := sha256.Sum256(body)
	spec := objstore.UploadSpec{Key: "f/abc123", ContentType: "application/pdf", SHA256Hex: hex.EncodeToString(sum[:]), MaxSize: 100}
	now := time.Now()

	if _, err := l.Stat(ctx, spec.Key); !errors.Is(err, objstore.ErrNotFound) {
		t.Fatalf("before upload: %v", err)
	}
	up, err := l.SignUpload(spec, 5*time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	if resp := doReq(t, up.Method, up.URL, up.Headers, body); resp.StatusCode != 200 {
		t.Fatalf("put: %d", resp.StatusCode)
	}
	info, err := l.Stat(ctx, spec.Key)
	if err != nil || info.Size != int64(len(body)) || info.ContentType != "application/pdf" {
		t.Fatalf("stat: %v %+v", err, info)
	}
	if head, _ := l.Head(ctx, spec.Key, 5); string(head) != "%PDF-" {
		t.Fatalf("head: %q", head)
	}

	dl, exp, err := l.SignDownload(spec.Key, "application/pdf", `we"ird.pdf`, "attachment", 5*time.Minute, now)
	if err != nil || !exp.After(now) {
		t.Fatal(err)
	}
	resp := doReq(t, "GET", dl, nil, nil)
	cd := resp.Header.Get("Content-Disposition")
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "application/pdf" || !strings.HasPrefix(cd, "attachment;") || strings.Contains(cd, `we"ird`) {
		t.Fatalf("download: %d %v", resp.StatusCode, resp.Header)
	}
	if r := doReq(t, "GET", strings.Replace(dl, "attachment", "inline", 1), nil, nil); r.StatusCode != 403 {
		t.Fatalf("tampered download: %d", r.StatusCode)
	}

	if err := l.Delete(ctx, spec.Key); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Stat(ctx, spec.Key); !errors.Is(err, objstore.ErrNotFound) {
		t.Fatalf("after delete: %v", err)
	}
}

func TestLocalRejectsBadUploads(t *testing.T) {
	l := newLocal(t)
	body := []byte("%PDF-1.7 hello")
	sum := sha256.Sum256(body)
	hexSum := hex.EncodeToString(sum[:])
	spec := objstore.UploadSpec{Key: "f/abc123", ContentType: "application/pdf", SHA256Hex: hexSum, MaxSize: 100}
	now := time.Now()

	up, _ := l.SignUpload(spec, 5*time.Minute, now)
	if r := doReq(t, up.Method, up.URL, up.Headers, []byte("%PDF-1.7 other bytes")); r.StatusCode != 400 {
		t.Errorf("wrong bytes: %d", r.StatusCode)
	}
	small := spec
	small.MaxSize = 3
	up, _ = l.SignUpload(small, 5*time.Minute, now)
	if r := doReq(t, up.Method, up.URL, up.Headers, body); r.StatusCode != 413 {
		t.Errorf("too large: %d", r.StatusCode)
	}
	up, _ = l.SignUpload(spec, 5*time.Minute, now)
	up.Headers["Content-Type"] = "text/html"
	if r := doReq(t, up.Method, up.URL, up.Headers, body); r.StatusCode != 403 {
		t.Errorf("changed content type: %d", r.StatusCode)
	}
	up, _ = l.SignUpload(spec, time.Minute, now.Add(-time.Hour))
	if r := doReq(t, up.Method, up.URL, up.Headers, body); r.StatusCode != 403 {
		t.Errorf("expired: %d", r.StatusCode)
	}
	for _, key := range []string{"../etc/passwd", "f/../../x", "F/ABC", "f//x", ""} {
		if _, err := l.SignUpload(objstore.UploadSpec{Key: key, ContentType: "x", SHA256Hex: hexSum}, time.Minute, now); err == nil {
			t.Errorf("key %q accepted", key)
		}
	}
	if _, err := l.Stat(context.Background(), "f/abc123"); !errors.Is(err, objstore.ErrNotFound) {
		t.Errorf("nothing may be stored after failed uploads: %v", err)
	}
}
