package objstore

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// S3Config configures an S3-compatible store. Signing uses AWS Signature V4 with the standard library only.
type S3Config struct {
	// Endpoint is how the API reaches the store (scheme://host[:port]).
	Endpoint string
	// PublicEndpoint is the host clients use in signed URLs. Defaults to Endpoint. The host is part of the
	// signature, so the same address must be reachable by clients.
	PublicEndpoint string
	Bucket         string
	Region         string
	AccessKey      string
	SecretKey      string
	// VirtualHosted puts the bucket in the host name (bucket.host) instead of the path (host/bucket).
	VirtualHosted bool
	HTTPClient    *http.Client
}

// S3 implements Store on an S3-compatible service.
type S3 struct{ cfg S3Config }

var _ Store = (*S3)(nil)

// NewS3 validates cfg and returns the store.
func NewS3(cfg S3Config) (*S3, error) {
	if cfg.Endpoint == "" || cfg.Bucket == "" || cfg.AccessKey == "" || cfg.SecretKey == "" {
		return nil, fmt.Errorf("objstore: S3 endpoint, bucket, access key and secret key are required")
	}
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	if cfg.PublicEndpoint == "" {
		cfg.PublicEndpoint = cfg.Endpoint
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 15 * time.Second}
	}
	return &S3{cfg: cfg}, nil
}

func (s *S3) SignUpload(spec UploadSpec, ttl time.Duration, now time.Time) (Upload, error) {
	raw, err := hex.DecodeString(spec.SHA256Hex)
	if err != nil || len(raw) != sha256.Size {
		return Upload{}, fmt.Errorf("objstore: sha256 must be 64 hex characters")
	}
	checksum := base64.StdEncoding.EncodeToString(raw)
	// Content-Type and the checksum are signed headers: S3 refuses an upload whose bytes or type differ.
	// (A size cap cannot be signed into a PUT; Complete re-checks the stored size.)
	headers := map[string]string{"content-type": spec.ContentType, "x-amz-checksum-sha256": checksum}
	u := s.presign(http.MethodPut, s.cfg.PublicEndpoint, spec.Key, headers, nil, ttl, now)
	return Upload{
		Method:    http.MethodPut,
		URL:       u,
		Headers:   map[string]string{"Content-Type": spec.ContentType, "x-amz-checksum-sha256": checksum},
		ExpiresAt: now.Add(ttl).UTC(),
	}, nil
}

func (s *S3) SignDownload(key, contentType, fileName, disposition string, ttl time.Duration, now time.Time) (string, time.Time, error) {
	if disposition != "attachment" {
		disposition = "inline"
	}
	extra := url.Values{}
	extra.Set("response-content-type", contentType)
	extra.Set("response-content-disposition", disposition+`; filename="`+sanitizeFileName(fileName)+`"`)
	return s.presign(http.MethodGet, s.cfg.PublicEndpoint, key, nil, extra, ttl, now), now.Add(ttl).UTC(), nil
}

func (s *S3) Stat(ctx context.Context, key string) (Info, error) {
	resp, err := s.do(ctx, http.MethodHead, key, nil)
	if err != nil {
		return Info{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return Info{}, ErrNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return Info{}, fmt.Errorf("s3 head: status %d", resp.StatusCode)
	}
	size, _ := strconv.ParseInt(resp.Header.Get("Content-Length"), 10, 64)
	return Info{Size: size, ContentType: resp.Header.Get("Content-Type")}, nil
}

func (s *S3) Head(ctx context.Context, key string, n int) ([]byte, error) {
	resp, err := s.do(ctx, http.MethodGet, key, map[string]string{"Range": fmt.Sprintf("bytes=0-%d", n-1)})
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrNotFound
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return nil, fmt.Errorf("s3 get: status %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, int64(n)))
}

func (s *S3) Delete(ctx context.Context, key string) error {
	resp, err := s.do(ctx, http.MethodDelete, key, nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 && resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("s3 delete: status %d", resp.StatusCode)
	}
	return nil
}

// do performs a server-side request through a short-lived presigned URL on the internal endpoint.
func (s *S3) do(ctx context.Context, method, key string, headers map[string]string) (*http.Response, error) {
	u := s.presign(method, s.cfg.Endpoint, key, nil, nil, time.Minute, time.Now())
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return nil, fmt.Errorf("s3 request: %w", err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := s.cfg.HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("s3 %s: %w", method, err)
	}
	return resp, nil
}

// presign builds a SigV4 query-signed URL (https://docs.aws.amazon.com/AmazonS3/latest/API/sigv4-query-string-auth.html).
// headers are signed headers (lowercase names) the client must send; the host is always signed.
func (s *S3) presign(method, endpoint, key string, headers map[string]string, extra url.Values, ttl time.Duration, now time.Time) string {
	base, _ := url.Parse(endpoint)
	host := base.Host
	path := "/" + key
	if s.cfg.VirtualHosted {
		host = s.cfg.Bucket + "." + host
	} else {
		path = "/" + s.cfg.Bucket + "/" + key
	}
	now = now.UTC()
	date, stamp := now.Format("20060102"), now.Format("20060102T150405Z")
	scope := date + "/" + s.cfg.Region + "/s3/aws4_request"

	signed := map[string]string{"host": host}
	for k, v := range headers {
		signed[strings.ToLower(k)] = strings.TrimSpace(v)
	}
	names := make([]string, 0, len(signed))
	for k := range signed {
		names = append(names, k)
	}
	sort.Strings(names)
	var canonHeaders strings.Builder
	for _, k := range names {
		canonHeaders.WriteString(k + ":" + signed[k] + "\n")
	}
	signedHeaders := strings.Join(names, ";")

	q := url.Values{}
	for k, v := range extra {
		q[k] = v
	}
	q.Set("X-Amz-Algorithm", "AWS4-HMAC-SHA256")
	q.Set("X-Amz-Credential", s.cfg.AccessKey+"/"+scope)
	q.Set("X-Amz-Date", stamp)
	q.Set("X-Amz-Expires", strconv.Itoa(int(ttl.Seconds())))
	q.Set("X-Amz-SignedHeaders", signedHeaders)
	canonQuery := canonicalQuery(q)

	canonical := strings.Join([]string{method, uriEncode(path, false), canonQuery, canonHeaders.String(), signedHeaders, "UNSIGNED-PAYLOAD"}, "\n")
	sum := sha256.Sum256([]byte(canonical))
	toSign := "AWS4-HMAC-SHA256\n" + stamp + "\n" + scope + "\n" + hex.EncodeToString(sum[:])

	k := hmacSHA256([]byte("AWS4"+s.cfg.SecretKey), date)
	k = hmacSHA256(k, s.cfg.Region)
	k = hmacSHA256(k, "s3")
	k = hmacSHA256(k, "aws4_request")
	sig := hex.EncodeToString(hmacSHA256(k, toSign))

	return base.Scheme + "://" + host + uriEncode(path, false) + "?" + canonQuery + "&X-Amz-Signature=" + sig
}

func canonicalQuery(q url.Values) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		for _, v := range q[k] {
			parts = append(parts, uriEncode(k, true)+"="+uriEncode(v, true))
		}
	}
	return strings.Join(parts, "&")
}

// uriEncode is the AWS flavour of percent-encoding: unreserved characters stay, "/" stays unless encodeSlash.
func uriEncode(s string, encodeSlash bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_', c == '.', c == '~':
			b.WriteByte(c)
		case c == '/' && !encodeSlash:
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

// sanitizeFileName keeps a download name safe inside a quoted header value.
func sanitizeFileName(n string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == '"' || r == '\\' || r == 0x7f {
			return '_'
		}
		return r
	}, n)
}
