package objstore

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// LocalPrefix is where the Local driver serves its signed URLs.
const LocalPrefix = "/api/v1/_storage/"

// keyRe limits keys to what the files module generates, so a key can never escape the storage directory.
var keyRe = regexp.MustCompile(`^[a-z0-9][a-z0-9/_-]{0,200}$`)

// Local stores objects in a directory and serves signed PUT/GET URLs itself. For development and tests only:
// it is one process, one disk, no replication.
type Local struct {
	dir     string
	baseURL string // scheme://host the clients reach this API on
	secret  []byte
}

var _ Store = (*Local)(nil)

// NewLocal creates the directory if needed.
func NewLocal(dir, baseURL string, secret []byte) (*Local, error) {
	if len(secret) < 16 {
		return nil, errors.New("objstore: local signing secret too short")
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("create storage dir: %w", err)
	}
	return &Local{dir: dir, baseURL: strings.TrimRight(baseURL, "/"), secret: secret}, nil
}

func (l *Local) path(key string) (string, error) {
	if !keyRe.MatchString(key) || strings.Contains(key, "..") || strings.Contains(key, "//") {
		return "", fmt.Errorf("invalid object key")
	}
	return filepath.Join(l.dir, filepath.FromSlash(key)), nil
}

// sign binds every parameter that matters to the URL.
func (l *Local) sign(parts ...string) string {
	m := hmac.New(sha256.New, l.secret)
	m.Write([]byte(strings.Join(parts, "\n")))
	return hex.EncodeToString(m.Sum(nil))
}

func (l *Local) SignUpload(spec UploadSpec, ttl time.Duration, now time.Time) (Upload, error) {
	if _, err := l.path(spec.Key); err != nil {
		return Upload{}, err
	}
	raw, err := hex.DecodeString(spec.SHA256Hex)
	if err != nil || len(raw) != sha256.Size {
		return Upload{}, errors.New("objstore: sha256 must be 64 hex characters")
	}
	exp := now.Add(ttl).Unix()
	q := url.Values{}
	q.Set("exp", strconv.FormatInt(exp, 10))
	q.Set("max", strconv.FormatInt(spec.MaxSize, 10))
	q.Set("sig", l.sign("PUT", spec.Key, spec.ContentType, spec.SHA256Hex, strconv.FormatInt(exp, 10), strconv.FormatInt(spec.MaxSize, 10)))
	return Upload{
		Method: http.MethodPut,
		URL:    l.baseURL + LocalPrefix + spec.Key + "?" + q.Encode(),
		Headers: map[string]string{
			"Content-Type":          spec.ContentType,
			"x-amz-checksum-sha256": base64.StdEncoding.EncodeToString(raw),
		},
		ExpiresAt: time.Unix(exp, 0).UTC(),
	}, nil
}

func (l *Local) SignDownload(key, contentType, fileName, disposition string, ttl time.Duration, now time.Time) (string, time.Time, error) {
	if _, err := l.path(key); err != nil {
		return "", time.Time{}, err
	}
	if disposition != "attachment" {
		disposition = "inline"
	}
	exp := now.Add(ttl).Unix()
	q := url.Values{}
	q.Set("exp", strconv.FormatInt(exp, 10))
	q.Set("ct", contentType)
	q.Set("cd", disposition+`; filename="`+sanitizeFileName(fileName)+`"`)
	q.Set("sig", l.sign("GET", key, strconv.FormatInt(exp, 10), contentType, q.Get("cd")))
	return l.baseURL + LocalPrefix + key + "?" + q.Encode(), time.Unix(exp, 0).UTC(), nil
}

func (l *Local) Stat(_ context.Context, key string) (Info, error) {
	p, err := l.path(key)
	if err != nil {
		return Info{}, ErrNotFound
	}
	st, err := os.Stat(p)
	if errors.Is(err, os.ErrNotExist) {
		return Info{}, ErrNotFound
	}
	if err != nil {
		return Info{}, fmt.Errorf("stat object: %w", err)
	}
	ct, _ := os.ReadFile(p + ".ct") //nolint:gosec // path built from a validated key
	return Info{Size: st.Size(), ContentType: string(ct)}, nil
}

func (l *Local) Head(_ context.Context, key string, n int) ([]byte, error) {
	p, err := l.path(key)
	if err != nil {
		return nil, ErrNotFound
	}
	f, err := os.Open(p) //nolint:gosec // path built from a validated key
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("open object: %w", err)
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, int64(n)))
	if err != nil {
		return nil, fmt.Errorf("read object: %w", err)
	}
	return b, nil
}

func (l *Local) Delete(_ context.Context, key string) error {
	p, err := l.path(key)
	if err != nil {
		return nil
	}
	for _, f := range []string{p, p + ".ct"} {
		if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("delete object: %w", err)
		}
	}
	return nil
}

// Mount serves the signed PUT and GET URLs. The signature is the only credential.
func (l *Local) Mount(mux *http.ServeMux) {
	mux.HandleFunc("PUT "+LocalPrefix+"{key...}", l.put)
	mux.HandleFunc("GET "+LocalPrefix+"{key...}", l.get)
}

func (l *Local) expired(q url.Values) bool {
	exp, err := strconv.ParseInt(q.Get("exp"), 10, 64)
	return err != nil || time.Now().Unix() > exp
}

func (l *Local) put(w http.ResponseWriter, r *http.Request) {
	key, q := r.PathValue("key"), r.URL.Query()
	ct := r.Header.Get("Content-Type")
	want, err := base64.StdEncoding.DecodeString(r.Header.Get("x-amz-checksum-sha256"))
	if err != nil || len(want) != sha256.Size {
		http.Error(w, "checksum header required", http.StatusBadRequest)
		return
	}
	wantHex := hex.EncodeToString(want)
	maxSize, _ := strconv.ParseInt(q.Get("max"), 10, 64)
	sig := l.sign("PUT", key, ct, wantHex, q.Get("exp"), q.Get("max"))
	if subtle.ConstantTimeCompare([]byte(sig), []byte(q.Get("sig"))) != 1 || l.expired(q) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	p, err := l.path(key)
	if err != nil {
		http.Error(w, "bad key", http.StatusBadRequest)
		return
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		slog.Error("local store mkdir failed", "error", err)
		http.Error(w, "storage error", http.StatusInternalServerError)
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".upload-*")
	if err != nil {
		slog.Error("local store temp file failed", "error", err)
		http.Error(w, "storage error", http.StatusInternalServerError)
		return
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(r.Body, maxSize+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		http.Error(w, "upload failed", http.StatusBadRequest)
		return
	}
	if n > maxSize {
		http.Error(w, "too large", http.StatusRequestEntityTooLarge)
		return
	}
	if hex.EncodeToString(h.Sum(nil)) != wantHex {
		http.Error(w, "checksum mismatch", http.StatusBadRequest)
		return
	}
	if err := os.WriteFile(p+".ct", []byte(ct), 0o600); err != nil { //nolint:gosec // p is built from a validated key
		http.Error(w, "storage error", http.StatusInternalServerError)
		return
	}
	if err := os.Rename(tmp.Name(), p); err != nil {
		http.Error(w, "storage error", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (l *Local) get(w http.ResponseWriter, r *http.Request) {
	key, q := r.PathValue("key"), r.URL.Query()
	sig := l.sign("GET", key, q.Get("exp"), q.Get("ct"), q.Get("cd"))
	if subtle.ConstantTimeCompare([]byte(sig), []byte(q.Get("sig"))) != 1 || l.expired(q) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	p, err := l.path(key)
	if err != nil {
		http.Error(w, "bad key", http.StatusBadRequest)
		return
	}
	f, err := os.Open(p) //nolint:gosec // path built from a validated key
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	defer func() { _ = f.Close() }()
	w.Header().Set("Content-Type", q.Get("ct"))
	w.Header().Set("Content-Disposition", q.Get("cd"))
	w.Header().Set("Cache-Control", "private, no-store")
	http.ServeContent(w, r, "", time.Time{}, f)
}
