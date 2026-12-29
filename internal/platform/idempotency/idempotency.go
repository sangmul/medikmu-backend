// Package idempotency implements the Idempotency-Key header of docs/api-conventions.md as HTTP middleware.
//
// Scope: authenticated user + method + path. Retention: 24 hours. The same key with the same body replays the
// original response (status, body, Location) with the header Idempotent-Replayed: true; the same key with a different
// body is 422 idempotency_conflict; a request still running with that key is 409 request_in_progress.
//
// Only successful (2xx) responses are remembered. A failed request created nothing, so its key is released and the
// client may retry (with a corrected body, too) under the same key. Run the middleware after authentication.
package idempotency

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
)

// Header is the request header carrying the key.
const Header = "Idempotency-Key"

const (
	// Retention is how long a key is remembered.
	Retention = 24 * time.Hour
	// StaleAfter is when an unfinished claim (a crashed process) may be taken over.
	StaleAfter = 2 * time.Minute
	maxKeyLen  = 64
	maxBody    = 1 << 20
)

// Key identifies one idempotent operation.
type Key struct {
	UserID     string
	FacilityID string // the caller's active facility; informational
	Method     string
	Path       string
	Value      string
}

// Response is a stored response.
type Response struct {
	Status      int
	ContentType string
	Location    string
	Body        []byte
}

// Outcome of Begin.
type Outcome int

// The possible outcomes of Begin.
const (
	Proceed    Outcome = iota // the caller owns the key and must run the request, then Complete or Release
	Replay                    // a finished request with the same body exists: replay Response
	Conflict                  // the key was used with a different body
	InProgress                // another request holds the key
)

// Store persists keys.
type Store interface {
	// Begin claims the key, or reports what holds it.
	Begin(ctx context.Context, k Key, requestHash string, now time.Time) (Outcome, Response, error)
	// Complete stores the response of the request that owns the key.
	Complete(ctx context.Context, k Key, resp Response, now time.Time) error
	// Release forgets a key whose request did not succeed.
	Release(ctx context.Context, k Key) error
	// Purge deletes keys older than Retention and returns how many.
	Purge(ctx context.Context, now time.Time) (int, error)
}

// Middleware wraps a handler for POST routes. Requests without the header pass through untouched.
func Middleware(store Store) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			value := r.Header.Get(Header)
			if value == "" || store == nil {
				next.ServeHTTP(w, r)
				return
			}
			who, ok := authctx.From(r.Context())
			if !ok {
				next.ServeHTTP(w, r) // not authenticated: the route's own auth answers
				return
			}
			if n := utf8.RuneCountInString(value); n > maxKeyLen || !printable(value) {
				httpx.ErrorDetails(w, http.StatusUnprocessableEntity, "invalid_request", "Idempotency-Key tidak valid.",
					map[string]string{"idempotency_key": fmt.Sprintf("must be 1-%d printable characters", maxKeyLen)})
				return
			}
			body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
			if err != nil {
				httpx.Error(w, http.StatusBadRequest, "invalid_request", "Permintaan tidak valid.")
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			sum := sha256.Sum256(body)
			k := Key{UserID: who.UserID, FacilityID: who.FacilityID, Method: r.Method, Path: r.URL.Path, Value: value}

			outcome, stored, err := store.Begin(r.Context(), k, hex.EncodeToString(sum[:]), time.Now())
			if err != nil {
				slog.Error("idempotency begin failed", "error", err)
				httpx.Error(w, http.StatusInternalServerError, "internal_error", "Terjadi kesalahan pada server.")
				return
			}
			switch outcome {
			case Replay:
				replay(w, stored)
			case Conflict:
				httpx.Error(w, http.StatusUnprocessableEntity, "idempotency_conflict", "Idempotency-Key ini sudah dipakai dengan isi permintaan yang berbeda.")
			case InProgress:
				httpx.Error(w, http.StatusConflict, "request_in_progress", "Permintaan dengan Idempotency-Key ini masih diproses.")
			default:
				run(next, w, r, store, k)
			}
		})
	}
}

func printable(s string) bool {
	for _, r := range s {
		if r < 0x21 || r > 0x7e {
			return false
		}
	}
	return true
}

func replay(w http.ResponseWriter, resp Response) {
	if resp.ContentType != "" {
		w.Header().Set("Content-Type", resp.ContentType)
	}
	if resp.Location != "" {
		w.Header().Set("Location", resp.Location)
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Idempotent-Replayed", "true")
	w.WriteHeader(resp.Status)
	_, _ = w.Write(resp.Body)
}

// run executes the handler against a recorder, forwards the response, then settles the key.
func run(next http.Handler, w http.ResponseWriter, r *http.Request, store Store, k Key) {
	rec := &recorder{ResponseWriter: w, status: http.StatusOK}
	panicked := true
	defer func() {
		if panicked { // the router's recoverer answers 500; the key must not stay claimed
			_ = store.Release(context.WithoutCancel(r.Context()), k)
		}
	}()
	next.ServeHTTP(rec, r)
	panicked = false

	// The request context may be cancelled by now (client gone); the result must still be recorded.
	ctx := context.WithoutCancel(r.Context())
	if rec.status >= 200 && rec.status < 300 {
		resp := Response{Status: rec.status, ContentType: w.Header().Get("Content-Type"), Location: w.Header().Get("Location"), Body: rec.body.Bytes()}
		if err := store.Complete(ctx, k, resp, time.Now()); err != nil {
			slog.Error("idempotency complete failed", "error", err)
		}
		return
	}
	if err := store.Release(ctx, k); err != nil {
		slog.Error("idempotency release failed", "error", err)
	}
}

type recorder struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (r *recorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorder) Write(b []byte) (int, error) {
	if r.status >= 200 && r.status < 300 && r.body.Len()+len(b) <= maxBody {
		r.body.Write(b)
	}
	return r.ResponseWriter.Write(b)
}

// Memory is an in-memory Store for tests and development without a database.
type Memory struct {
	mu   sync.Mutex
	rows map[Key]*memRow
}

type memRow struct {
	hash    string
	created time.Time
	done    bool
	resp    Response
}

var _ Store = (*Memory)(nil)

// NewMemory returns an empty in-memory store.
func NewMemory() *Memory { return &Memory{rows: map[Key]*memRow{}} }

func scope(k Key) Key { return Key{UserID: k.UserID, Method: k.Method, Path: k.Path, Value: k.Value} }

func (m *Memory) Begin(_ context.Context, k Key, hash string, now time.Time) (Outcome, Response, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := scope(k)
	if r, ok := m.rows[id]; ok {
		expired := now.Sub(r.created) >= Retention || (!r.done && now.Sub(r.created) >= StaleAfter)
		if !expired {
			switch {
			case r.hash != hash:
				return Conflict, Response{}, nil
			case !r.done:
				return InProgress, Response{}, nil
			default:
				return Replay, r.resp, nil
			}
		}
	}
	m.rows[id] = &memRow{hash: hash, created: now}
	return Proceed, Response{}, nil
}

func (m *Memory) Complete(_ context.Context, k Key, resp Response, _ time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.rows[scope(k)]
	if !ok {
		return errors.New("idempotency key not claimed")
	}
	r.done, r.resp = true, resp
	return nil
}

func (m *Memory) Release(_ context.Context, k Key) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.rows, scope(k))
	return nil
}

func (m *Memory) Purge(_ context.Context, now time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for k, r := range m.rows {
		if now.Sub(r.created) >= Retention {
			delete(m.rows, k)
			n++
		}
	}
	return n, nil
}
