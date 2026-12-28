package idempotency_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/dbtest"
	"github.com/sangmul/medikmu-backend/internal/platform/idempotency"
)

const (
	userA = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	userB = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
)

// counter is a handler that "creates" something: it counts how often it really ran.
type counter struct {
	n       atomic.Int32
	status  int
	started chan struct{}
	release chan struct{}
}

func (c *counter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n := c.n.Add(1)
	if c.started != nil {
		c.started <- struct{}{}
		<-c.release
	}
	status := c.status
	if status == 0 {
		status = http.StatusCreated
	}
	if status < 300 {
		w.Header().Set("Location", fmt.Sprintf("/things/%d", n))
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"n":%d}`, n)
}

func serve(store idempotency.Store, h http.Handler, user, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/api/v1/things", strings.NewReader(body))
	if key != "" {
		req.Header.Set(idempotency.Header, key)
	}
	req = req.WithContext(authctx.With(req.Context(), authctx.Principal{UserID: user}))
	rec := httptest.NewRecorder()
	idempotency.Middleware(store)(h).ServeHTTP(rec, req)
	return rec
}

// suite runs the same behavioural tests against every Store implementation.
func suite(t *testing.T, newStore func(t *testing.T) idempotency.Store) {
	t.Run("same key and body replays the original response", func(t *testing.T) {
		store, h := newStore(t), &counter{}
		first := serve(store, h, userA, "key-1", `{"a":1}`)
		second := serve(store, h, userA, "key-1", `{"a":1}`)
		if h.n.Load() != 1 {
			t.Fatalf("handler ran %d times", h.n.Load())
		}
		if second.Code != http.StatusCreated || second.Body.String() != first.Body.String() ||
			second.Header().Get("Location") != "/things/1" || second.Header().Get("Idempotent-Replayed") != "true" ||
			!strings.HasPrefix(second.Header().Get("Content-Type"), "application/json") {
			t.Fatalf("replay: %d %q %v", second.Code, second.Body.String(), second.Header())
		}
		if first.Header().Get("Idempotent-Replayed") != "" {
			t.Fatal("the first response is not a replay")
		}
	})
	t.Run("same key, different body is 422 idempotency_conflict", func(t *testing.T) {
		store, h := newStore(t), &counter{}
		serve(store, h, userA, "key-1", `{"a":1}`)
		rec := serve(store, h, userA, "key-1", `{"a":2}`)
		if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), `"idempotency_conflict"`) || h.n.Load() != 1 {
			t.Fatalf("%d %s runs=%d", rec.Code, rec.Body.String(), h.n.Load())
		}
	})
	t.Run("scope is user and path", func(t *testing.T) {
		store, h := newStore(t), &counter{}
		serve(store, h, userA, "key-1", `{}`)
		serve(store, h, userB, "key-1", `{}`) // another user: independent
		if h.n.Load() != 2 {
			t.Fatalf("runs %d", h.n.Load())
		}
		req := httptest.NewRequest("POST", "/api/v1/other", strings.NewReader(`{}`))
		req.Header.Set(idempotency.Header, "key-1")
		req = req.WithContext(authctx.With(req.Context(), authctx.Principal{UserID: userA}))
		idempotency.Middleware(store)(h).ServeHTTP(httptest.NewRecorder(), req) // another path: independent
		if h.n.Load() != 3 {
			t.Fatalf("runs %d", h.n.Load())
		}
	})
	t.Run("without the header every request runs", func(t *testing.T) {
		store, h := newStore(t), &counter{}
		serve(store, h, userA, "", `{}`)
		serve(store, h, userA, "", `{}`)
		if h.n.Load() != 2 {
			t.Fatalf("runs %d", h.n.Load())
		}
	})
	t.Run("a failed request releases the key", func(t *testing.T) {
		store := newStore(t)
		failing := &counter{status: http.StatusConflict}
		if rec := serve(store, failing, userA, "key-1", `{"a":1}`); rec.Code != http.StatusConflict {
			t.Fatal(rec.Code)
		}
		ok := &counter{}
		if rec := serve(store, ok, userA, "key-1", `{"a":2}`); rec.Code != http.StatusCreated || rec.Header().Get("Idempotent-Replayed") != "" {
			t.Fatalf("retry after failure: %d %v", rec.Code, rec.Header())
		}
	})
	t.Run("a request still running is 409 request_in_progress", func(t *testing.T) {
		store := newStore(t)
		slow := &counter{started: make(chan struct{}), release: make(chan struct{})}
		done := make(chan struct{})
		go func() { serve(store, slow, userA, "key-1", `{}`); close(done) }()
		<-slow.started
		rec := serve(store, &counter{}, userA, "key-1", `{}`)
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"request_in_progress"`) {
			t.Fatalf("%d %s", rec.Code, rec.Body.String())
		}
		close(slow.release)
		<-done
		if rec := serve(store, &counter{}, userA, "key-1", `{}`); rec.Header().Get("Idempotent-Replayed") != "true" {
			t.Fatalf("after completion: %d %v", rec.Code, rec.Header())
		}
	})
	t.Run("parallel retries create exactly once", func(t *testing.T) {
		store, h := newStore(t), &counter{}
		var wg sync.WaitGroup
		codes := make([]int, 10)
		for i := range codes {
			wg.Add(1)
			go func() {
				defer wg.Done()
				codes[i] = serve(store, h, userA, "key-1", `{}`).Code
			}()
		}
		wg.Wait()
		if h.n.Load() != 1 {
			t.Fatalf("handler ran %d times", h.n.Load())
		}
		for _, c := range codes {
			if c != http.StatusCreated && c != http.StatusConflict {
				t.Errorf("code %d", c)
			}
		}
	})
	t.Run("invalid keys are rejected", func(t *testing.T) {
		store, h := newStore(t), &counter{}
		for name, key := range map[string]string{"too long": strings.Repeat("k", 65), "space": "a b", "control": "a\tb"} {
			if rec := serve(store, h, userA, key, `{}`); rec.Code != http.StatusUnprocessableEntity {
				t.Errorf("%s: %d", name, rec.Code)
			}
		}
		if rec := serve(store, h, userA, strings.Repeat("k", 64), `{}`); rec.Code != http.StatusCreated {
			t.Errorf("64 chars: %d", rec.Code)
		}
	})
	t.Run("keys expire after 24 hours", func(t *testing.T) {
		store := newStore(t)
		k := idempotency.Key{UserID: userA, Method: "POST", Path: "/p", Value: "k"}
		now := time.Now()
		if o, _, err := store.Begin(context.Background(), k, "h", now); err != nil || o != idempotency.Proceed {
			t.Fatalf("begin: %v %v", o, err)
		}
		if err := store.Complete(context.Background(), k, idempotency.Response{Status: 201, Body: []byte("{}")}, now); err != nil {
			t.Fatal(err)
		}
		if o, _, _ := store.Begin(context.Background(), k, "h", now.Add(23*time.Hour)); o != idempotency.Replay {
			t.Fatalf("23h: %v", o)
		}
		if o, _, _ := store.Begin(context.Background(), k, "other", now.Add(25*time.Hour)); o != idempotency.Proceed {
			t.Fatalf("25h with another body: %v", o)
		}
	})
	t.Run("an abandoned claim can be taken over", func(t *testing.T) {
		store := newStore(t)
		k := idempotency.Key{UserID: userA, Method: "POST", Path: "/p", Value: "k"}
		now := time.Now()
		_, _, _ = store.Begin(context.Background(), k, "h", now)
		if o, _, _ := store.Begin(context.Background(), k, "h", now.Add(time.Minute)); o != idempotency.InProgress {
			t.Fatalf("1m: %v", o)
		}
		if o, _, _ := store.Begin(context.Background(), k, "h", now.Add(idempotency.StaleAfter+time.Second)); o != idempotency.Proceed {
			t.Fatalf("stale: %v", o)
		}
	})
	t.Run("purge removes old keys", func(t *testing.T) {
		store := newStore(t)
		k := idempotency.Key{UserID: userA, Method: "POST", Path: "/p", Value: "k"}
		now := time.Now()
		_, _, _ = store.Begin(context.Background(), k, "h", now)
		_ = store.Complete(context.Background(), k, idempotency.Response{Status: 201}, now)
		if n, err := store.Purge(context.Background(), now.Add(time.Hour)); err != nil || n != 0 {
			t.Fatalf("early purge: %d %v", n, err)
		}
		if n, err := store.Purge(context.Background(), now.Add(25*time.Hour)); err != nil || n != 1 {
			t.Fatalf("purge: %d %v", n, err)
		}
	})
}

func TestMemoryStore(t *testing.T) {
	suite(t, func(*testing.T) idempotency.Store { return idempotency.NewMemory() })
}

func TestPostgresStore(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping Postgres integration test")
	}
	suite(t, func(t *testing.T) idempotency.Store {
		pool := newPool(t, url)
		for _, id := range []string{userA, userB} {
			if _, err := pool.Exec(context.Background(), `INSERT INTO users (id, email, password_hash, full_name) VALUES ($1, $2, 'x', 'u')`, id, id+"@example.com"); err != nil {
				t.Fatal(err)
			}
		}
		return idempotency.NewPostgres(pool)
	})
}

// newPool returns a pool on a throwaway schema with every migration applied.
func newPool(t *testing.T, url string) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("t_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		unlock := dbtest.Lock(ctx, t, url)
		_, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		unlock()
		admin.Close()
	})
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	unlock := dbtest.Lock(ctx, t, url) // migrations (pg_trgm) must not run in parallel with other test processes
	files, err := filepath.Glob("../../../migrations/*.up.sql")
	if err != nil || len(files) == 0 {
		t.Fatalf("no migrations found: %v", err)
	}
	sort.Strings(files)
	for _, f := range files {
		sql, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("apply %s: %v", f, err)
		}
	}
	unlock()
	return pool
}
