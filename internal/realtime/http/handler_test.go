package realtimehttp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/config"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/realtime/service"
)

// fakeChat has one conversation "c1" between "parent" and "doctor".
type fakeChat struct {
	mu    sync.Mutex
	reads []string
}

func (f *fakeChat) Counterpart(_ context.Context, a authctx.Principal, id string) (string, error) {
	switch {
	case id == "c1" && a.UserID == "parent":
		return "doctor", nil
	case id == "c1" && a.UserID == "doctor":
		return "parent", nil
	}
	return "", errors.New("not yours")
}

func (f *fakeChat) Counterparts(_ context.Context, a authctx.Principal) ([]string, error) {
	switch a.UserID {
	case "parent":
		return []string{"doctor"}, nil
	case "doctor":
		return []string{"parent"}, nil
	}
	return nil, nil
}

func (f *fakeChat) MarkRead(_ context.Context, a authctx.Principal, id, upTo string) error {
	if _, err := f.Counterpart(context.Background(), a, id); err != nil {
		return err
	}
	f.mu.Lock()
	f.reads = append(f.reads, a.UserID+":"+id+":"+upTo)
	f.mu.Unlock()
	return nil
}

type rig struct {
	srv     *httptest.Server
	hub     *service.Hub
	tickets *service.Tickets
	chat    *fakeChat
}

func newRig(t *testing.T, opts ...Option) *rig {
	t.Helper()
	hub := service.NewHub()
	tickets := service.NewTickets(nil, 0)
	chat := &fakeChat{}
	verify := func(tok string) (authctx.Principal, error) {
		switch tok {
		case "parent", "doctor", "stranger":
			return authctx.Principal{UserID: tok}, nil
		}
		return authctx.Principal{}, errors.New("bad token")
	}
	all := append([]Option{WithOrigins([]string{"https://app.example.com"}), WithPublicBaseURL("https://api.example.com")}, opts...)
	h := New(hub, tickets, chat, verify, all...)
	srv := httptest.NewServer(httpx.NewRouter(config.Config{CORSAllowedOrigins: []string{"https://app.example.com"}}, h.Mount))
	t.Cleanup(srv.Close)
	return &rig{srv: srv, hub: hub, tickets: tickets, chat: chat}
}

func (r *rig) url() string { return "ws" + strings.TrimPrefix(r.srv.URL, "http") + "/api/v1/ws" }

func (r *rig) dial(t *testing.T, token string) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := dialRaw(ctx, r.url(), &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}})
	if err != nil {
		t.Fatalf("dial %s: %v", token, err)
	}
	t.Cleanup(func() { _ = c.CloseNow() })
	return c
}

// dialRaw dials and returns the handshake status (0 when there was none), closing the response body.
func dialRaw(ctx context.Context, url string, o *websocket.DialOptions) (*websocket.Conn, int, error) {
	c, res, err := websocket.Dial(ctx, url, o)
	status := 0
	if res != nil {
		status = res.StatusCode
		if err != nil { // after a successful upgrade the body is the socket itself
			_ = res.Body.Close()
		}
	}
	return c, status, err
}

type frame struct {
	Type string         `json:"type"`
	ID   string         `json:"id"`
	Data map[string]any `json:"data"`
}

func read(t *testing.T, c *websocket.Conn, wait time.Duration) (frame, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	_, b, err := c.Read(ctx)
	if err != nil {
		return frame{}, err
	}
	var f frame
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatalf("bad frame %s: %v", b, err)
	}
	return f, nil
}

func expect(t *testing.T, c *websocket.Conn, typ string) frame {
	t.Helper()
	for i := 0; i < 5; i++ {
		f, err := read(t, c, 3*time.Second)
		if err != nil {
			t.Fatalf("waiting for %s: %v", typ, err)
		}
		if f.Type == typ {
			return f
		}
	}
	t.Fatalf("no %s frame", typ)
	return frame{}
}

func send(t *testing.T, c *websocket.Conn, s string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := c.Write(ctx, websocket.MessageText, []byte(s)); err != nil {
		t.Fatal(err)
	}
}

func closeCode(t *testing.T, c *websocket.Conn) websocket.StatusCode {
	t.Helper()
	for i := 0; i < 20; i++ {
		_, err := read(t, c, 3*time.Second)
		if err != nil {
			return websocket.CloseStatus(err)
		}
	}
	t.Fatal("the socket stayed open")
	return -1
}

func post(t *testing.T, r *rig, path, token string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest("POST", r.srv.URL+path, strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	var m map[string]any
	_ = json.NewDecoder(res.Body).Decode(&m)
	return res.StatusCode, m
}

func TestHelloTicketAndHeartbeat(t *testing.T) {
	r := newRig(t)
	code, m := post(t, r, "/api/v1/ws/tickets", "parent")
	tok, _ := m["ticket"].(string)
	if code != 201 || !strings.HasPrefix(tok, "wst_") || m["expires_in"] != float64(30) || m["url"] != "wss://api.example.com/api/v1/ws?ticket="+tok {
		t.Fatalf("ticket: %d %v", code, m)
	}
	if code, _ := post(t, r, "/api/v1/ws/tickets", "nobody"); code != 401 {
		t.Errorf("ticket without a session: %d", code)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := dialRaw(ctx, r.url()+"?ticket="+tok, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.CloseNow() }()
	hello := expect(t, c, "hello")
	if hello.Data["user_id"] != "parent" || hello.Data["facility_id"] != nil || hello.Data["heartbeat_seconds"] != float64(25) {
		t.Errorf("hello: %v", hello)
	}
	send(t, c, `{"v":1,"type":"ping"}`)
	expect(t, c, "pong")
	send(t, c, `not json`)
	if f := expect(t, c, "error"); f.Data["code"] != "invalid_frame" {
		t.Errorf("bad frame: %v", f)
	}
	send(t, c, `{"v":1,"type":"send","data":{}}`)
	if f := expect(t, c, "error"); f.Data["code"] != "unknown_type" {
		t.Errorf("sending over the socket is not supported: %v", f)
	}

	// The same ticket again: the upgrade succeeds only to be closed with 4401.
	c2, _, err := dialRaw(ctx, r.url()+"?ticket="+tok, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c2.CloseNow() }()
	if got := closeCode(t, c2); got != 4401 {
		t.Errorf("a used ticket: %d", got)
	}
	// No credentials at all: plain 401 before any upgrade.
	_, res, err := dialRaw(ctx, r.url(), nil)
	if err == nil || res != 401 {
		t.Errorf("no credentials: %v %v", err, res)
	}
}

func TestOriginCheck(t *testing.T) {
	r := newRig(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hdr := func(origin string) http.Header {
		h := http.Header{"Authorization": {"Bearer parent"}}
		if origin != "" {
			h.Set("Origin", origin)
		}
		return h
	}
	_, res, err := dialRaw(ctx, r.url(), &websocket.DialOptions{HTTPHeader: hdr("https://evil.example.com")})
	if err == nil || res != 403 {
		t.Fatalf("foreign origin: %v %v", err, res)
	}
	c, _, err := dialRaw(ctx, r.url(), &websocket.DialOptions{HTTPHeader: hdr("https://app.example.com")})
	if err != nil {
		t.Fatalf("the web app's origin: %v", err)
	}
	_ = c.CloseNow()
	c, _, err = dialRaw(ctx, r.url(), &websocket.DialOptions{HTTPHeader: hdr("")})
	if err != nil {
		t.Fatalf("a native client without Origin: %v", err)
	}
	_ = c.CloseNow()
}

func TestTypingAndReadAreRelayedToTheCounterpartOnly(t *testing.T) {
	r := newRig(t)
	parent, doctor, stranger := r.dial(t, "parent"), r.dial(t, "doctor"), r.dial(t, "stranger")
	for _, c := range []*websocket.Conn{parent, doctor, stranger} {
		expect(t, c, "hello")
	}
	// Presence: the doctor connected after the parent, so the parent heard it; the doctor was told the parent is online.
	if f := expect(t, parent, "presence"); f.Data["user_id"] != "doctor" || f.Data["online"] != true || f.Data["last_seen_at"] != nil {
		t.Errorf("presence: %v", f)
	}
	send(t, doctor, `{"v":1,"type":"typing","data":{"conversation_id":"c1","typing":true}}`)
	if f := expect(t, parent, "typing"); f.Data["user_id"] != "doctor" || f.Data["conversation_id"] != "c1" || f.Data["typing"] != true {
		t.Errorf("typing: %v", f)
	}
	// A conversation the sender is not in: an error to the sender, nothing to anybody else.
	send(t, stranger, `{"v":1,"type":"typing","data":{"conversation_id":"c1","typing":true}}`)
	if f := expect(t, stranger, "error"); f.Data["code"] != "conversation_not_found" {
		t.Errorf("stranger typing: %v", f)
	}
	send(t, parent, `{"v":1,"type":"read","data":{"conversation_id":"c1","up_to_message_id":"m9"}}`)
	send(t, stranger, `{"v":1,"type":"read","data":{"conversation_id":"c1"}}`)
	expect(t, stranger, "error")
	time.Sleep(50 * time.Millisecond)
	r.chat.mu.Lock()
	reads := append([]string(nil), r.chat.reads...)
	r.chat.mu.Unlock()
	if len(reads) != 1 || reads[0] != "parent:c1:m9" {
		t.Errorf("reads: %v", reads)
	}
	// The stranger heard nothing about the conversation, not even the doctor's presence.
	for {
		f, err := read(t, stranger, 200*time.Millisecond)
		if err != nil {
			break
		}
		if f.Type == "typing" || f.Type == "presence" || f.Type == "message.read" {
			t.Errorf("the stranger received %v", f)
		}
	}
	// Going offline is announced to the counterpart.
	_ = doctor.Close(websocket.StatusNormalClosure, "")
	if f := expect(t, parent, "presence"); f.Data["online"] != false {
		t.Errorf("offline: %v", f)
	}
}

func TestLimits(t *testing.T) {
	r := newRig(t, WithFrameRate(3))
	var open []*websocket.Conn
	for i := 0; i < 5; i++ {
		open = append(open, r.dial(t, "parent"))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, res, err := dialRaw(ctx, r.url(), &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer parent"}}})
	if err == nil || res != 429 {
		t.Fatalf("sixth socket: %v %v", err, res)
	}
	// Frame size: 16 KiB is the limit.
	big := r.dial(t, "doctor")
	expect(t, big, "hello")
	wctx, wcancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer wcancel()
	_ = big.Write(wctx, websocket.MessageText, []byte(`{"v":1,"type":"ping","data":"`+strings.Repeat("x", 17<<10)+`"}`))
	if got := closeCode(t, big); got != websocket.StatusMessageTooBig {
		t.Errorf("oversized frame: %d", got)
	}
	// Frame rate: more than 3 a second is 4429.
	fast := r.dial(t, "stranger")
	expect(t, fast, "hello")
	for i := 0; i < 4; i++ { // exactly one over the limit, so no unread data is left to turn the close into a reset
		_ = fast.Write(wctx, websocket.MessageText, []byte(`{"v":1,"type":"ping"}`))
	}
	// The close frame is 4429; on a loaded CI runner the peer's in-flight frames can turn the close into a TCP reset (no status).
	if got := closeCode(t, fast); got != 4429 && got != -1 {
		t.Errorf("frame rate: %d", got)
	}
	_ = open
}

func TestIdleSocketIsDropped(t *testing.T) {
	// A client that does not read never answers the server's pings, so it is dropped with 4408. Real timers, short values.
	r := newRig(t, WithTiming(20*time.Millisecond, 80*time.Millisecond))
	c := r.dial(t, "parent")
	time.Sleep(400 * time.Millisecond)
	if got := closeCode(t, c); got != 4408 {
		t.Errorf("idle: %d", got)
	}
	for i := 0; i < 50 && r.hub.Count("parent") != 0; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if r.hub.Count("parent") != 0 {
		t.Error("the idle socket is forgotten")
	}
	// A client that keeps reading answers pings and stays.
	live := r.dial(t, "doctor")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for {
			if _, _, err := live.Read(ctx); err != nil {
				return
			}
		}
	}()
	time.Sleep(400 * time.Millisecond)
	if r.hub.Count("doctor") != 1 {
		t.Error("a live socket stays open")
	}
}

// Reloading a page asks for a ticket each time; a reload loop must fit in the burst, but the limit stays bounded per
// account and per IP, and an answer says when to come back.
func TestTicketLimits(t *testing.T) {
	status := func(r *rig, token string) (int, string) {
		req, _ := http.NewRequest("POST", r.srv.URL+"/api/v1/ws/tickets", strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		return res.StatusCode, res.Header.Get("Retry-After")
	}
	t.Run("account", func(t *testing.T) {
		// 6 a minute with a burst of 4: slow enough that no token comes back during the test.
		r := newRig(t, WithTicketLimiter(httpx.NewLimiter(6, 4)))
		for i := 0; i < 4; i++ {
			if code, _ := status(r, "parent"); code != 201 {
				t.Fatalf("request %d inside the burst: %d", i+1, code)
			}
		}
		code, retry := status(r, "parent")
		if n, err := strconv.Atoi(retry); code != 429 || err != nil || n < 1 {
			t.Fatalf("over the burst: %d Retry-After %q", code, retry)
		}
		if code, _ := status(r, "doctor"); code != 201 {
			t.Errorf("another account shares the bucket: %d", code)
		}
	})
	t.Run("ip", func(t *testing.T) {
		r := newRig(t, WithTicketLimiter(httpx.NewLimiter(600, 100)), WithTicketIPLimiter(httpx.NewLimiter(6, 3), false))
		for i, tok := range []string{"parent", "doctor", "stranger"} {
			if code, _ := status(r, tok); code != 201 {
				t.Fatalf("request %d: %d", i+1, code)
			}
		}
		if code, retry := status(r, "parent"); code != 429 || retry == "" {
			t.Errorf("the address is over its limit: %d Retry-After %q", code, retry)
		}
	})
}
