// Package realtimehttp serves the WebSocket gateway: POST /ws/tickets and GET /ws. See docs/realtime.md for the frames.
package realtimehttp

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/platform/httpx"
	"github.com/sangmul/medikmu-backend/internal/realtime/domain"
	"github.com/sangmul/medikmu-backend/internal/realtime/service"
)

// Chat is what the socket needs from the chat module. Participants are resolved there; the hub never guesses who may hear what.
type Chat interface {
	// Counterpart is the other participant of a conversation the caller takes part in; any error means "not yours".
	Counterpart(ctx context.Context, a authctx.Principal, conversationID string) (string, error)
	// Counterparts are the users the caller shares a conversation with.
	Counterparts(ctx context.Context, a authctx.Principal) ([]string, error)
	// MarkRead has the same effect as POST /conversations/{id}/read (and tells the sender).
	MarkRead(ctx context.Context, a authctx.Principal, conversationID, upToMessageID string) error
}

// Handler serves the endpoints.
type Handler struct {
	hub          *service.Hub
	tickets      *service.Tickets
	chat         Chat
	verify       httpx.TokenVerifier
	origins      map[string]bool
	publicBase   string
	ticketLimit  *httpx.Limiter
	ticketIP     *httpx.Limiter
	trustProxy   bool
	heartbeat    time.Duration
	idle         time.Duration
	frameLimit   int
	frameRate    int
	writeTimeout time.Duration
}

// Option customises a Handler.
type Option func(*Handler)

// WithOrigins sets the browser origins allowed to open a socket (CORS_ALLOWED_ORIGINS).
func WithOrigins(origins []string) Option {
	return func(h *Handler) {
		for _, o := range origins {
			if o = strings.TrimRight(strings.TrimSpace(o), "/"); o != "" {
				h.origins[o] = true
			}
		}
	}
}

// WithPublicBaseURL sets how clients reach the API; the ticket's url is derived from it (http -> ws, https -> wss).
func WithPublicBaseURL(u string) Option {
	return func(h *Handler) { h.publicBase = strings.TrimRight(u, "/") }
}

// WithTicketLimiter limits ticket requests per account.
func WithTicketLimiter(l *httpx.Limiter) Option { return func(h *Handler) { h.ticketLimit = l } }

// WithTicketIPLimiter also limits ticket requests per client IP, so many accounts cannot be used to get around the account limit.
// It should be looser than the account limit because several people can share one address (an office, a clinic's Wi-Fi).
// trustProxy has the meaning it has for httpx.Limiter.Middleware.
func WithTicketIPLimiter(l *httpx.Limiter, trustProxy bool) Option {
	return func(h *Handler) { h.ticketIP, h.trustProxy = l, trustProxy }
}

// tooMany answers 429 with Retry-After in whole seconds, rounded up (never 0).
func tooMany(w http.ResponseWriter, retry time.Duration) {
	secs := int(retry.Seconds())
	if time.Duration(secs)*time.Second < retry {
		secs++
	}
	if secs < 1 {
		secs = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	httpx.Error(w, http.StatusTooManyRequests, "rate_limited", "Terlalu banyak permintaan. Coba lagi nanti.")
}

// WithTiming changes the heartbeat interval and the idle limit (tests).
func WithTiming(heartbeat, idle time.Duration) Option {
	return func(h *Handler) { h.heartbeat, h.idle = heartbeat, idle }
}

// WithFrameRate changes the frames a second a client may send (tests).
func WithFrameRate(n int) Option { return func(h *Handler) { h.frameRate = n } }

// New returns a Handler and connects presence: when a user's first socket opens or last one closes, their conversation
// counterparts who are online are told.
func New(hub *service.Hub, tickets *service.Tickets, chat Chat, verify httpx.TokenVerifier, opts ...Option) *Handler {
	h := &Handler{hub: hub, tickets: tickets, chat: chat, verify: verify, origins: map[string]bool{},
		heartbeat: domain.HeartbeatSeconds * time.Second, idle: domain.IdleTimeout, frameLimit: domain.MaxFrameBytes,
		frameRate: domain.FramesPerSecond, writeTimeout: 10 * time.Second}
	for _, o := range opts {
		o(h)
	}
	hub.OnPresence = h.presence
	return h
}

// Mount registers the routes. The upgrade route authenticates itself (a ticket or a Bearer token).
func (h *Handler) Mount(mux *http.ServeMux) {
	mux.Handle("POST /api/v1/ws/tickets", httpx.RequireAuth(h.verify)(http.HandlerFunc(h.issue)))
	mux.HandleFunc("GET /api/v1/ws", h.connect)
}

func (h *Handler) issue(w http.ResponseWriter, r *http.Request) {
	a, _ := authctx.From(r.Context())
	if h.ticketLimit != nil {
		if ok, retry := h.ticketLimit.Allow(a.UserID); !ok {
			tooMany(w, retry)
			return
		}
	}
	if h.ticketIP != nil {
		if ok, retry := h.ticketIP.Allow(httpx.ClientIP(r, h.trustProxy)); !ok {
			tooMany(w, retry)
			return
		}
	}
	tok, err := h.tickets.Issue(a)
	if err != nil {
		slog.Error("issue ws ticket", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal", "Terjadi kesalahan pada server.")
		return
	}
	base := h.publicBase
	switch {
	case strings.HasPrefix(base, "https://"):
		base = "wss://" + strings.TrimPrefix(base, "https://")
	case strings.HasPrefix(base, "http://"):
		base = "ws://" + strings.TrimPrefix(base, "http://")
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, http.StatusCreated, map[string]any{"ticket": tok, "url": base + "/api/v1/ws?ticket=" + tok, "expires_in": int(h.tickets.TTL().Seconds())})
}

// originAllowed: native clients send no Origin; a browser's must be one of the configured web origins.
func (h *Handler) originAllowed(r *http.Request) bool {
	o := r.Header.Get("Origin")
	return o == "" || h.origins[strings.TrimRight(o, "/")]
}

func (h *Handler) connect(w http.ResponseWriter, r *http.Request) {
	if !h.originAllowed(r) {
		httpx.Error(w, http.StatusForbidden, "origin_not_allowed", "Origin tidak diizinkan.")
		return
	}
	var who authctx.Principal
	badTicket := false
	if tok := r.URL.Query().Get("ticket"); tok != "" {
		p, ok := h.tickets.Redeem(tok)
		who, badTicket = p, !ok
	} else {
		p, err := httpx.PrincipalFromRequest(r, h.verify)
		if err != nil {
			w.Header().Set("WWW-Authenticate", `Bearer realm="medikmu"`)
			httpx.Error(w, http.StatusUnauthorized, "unauthorized", "Sesi tidak valid. Silakan masuk kembali.")
			return
		}
		who = p
	}
	if !badTicket && h.hub.Count(who.UserID) >= domain.MaxConnsPerUser {
		w.Header().Set("Retry-After", "5")
		httpx.Error(w, http.StatusTooManyRequests, "rate_limited", "Terlalu banyak koneksi terbuka.")
		return
	}
	// The origin was checked above against the configured list, so the library's same-host check is skipped.
	act := &activity{}
	act.touch()
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true, OnPongReceived: func(context.Context, []byte) { act.touch() }})
	if err != nil {
		return // Accept has answered
	}
	if badTicket {
		_ = c.Close(domain.CloseUnauthorized, "ticket_invalid")
		return
	}
	h.serve(r.Context(), c, who, act)
}

func (h *Handler) serve(parent context.Context, c *websocket.Conn, who authctx.Principal, act *activity) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	c.SetReadLimit(int64(h.frameLimit))
	var closeOnce sync.Once
	conn := service.NewConn(who, func(code int, reason string) {
		closeOnce.Do(func() {
			// Close sends the close frame and waits for the peer's; the context is cancelled only afterwards, or the reader
			// would tear the connection down before the peer learns why.
			go func() {
				_ = c.Close(websocket.StatusCode(code), reason)
				cancel()
			}()
		})
	})
	if err := h.hub.Add(conn); err != nil {
		_ = c.Close(domain.CloseRateLimited, "too many connections")
		return
	}
	defer h.hub.Remove(conn)
	hello, _ := h.hub.Encode(domain.EventHello, map[string]any{"user_id": who.UserID, "facility_id": nilIfEmpty(who.FacilityID), "heartbeat_seconds": int(h.heartbeat.Seconds())})
	conn.Deliver(hello)
	go h.announce(ctx, conn)
	go h.writer(ctx, c, conn)
	go h.pinger(ctx, c, conn, act)
	h.reader(ctx, c, conn, act)
	// Leave through the same path as a server-initiated close, so the peer gets a close frame, not a reset.
	conn.Close(domain.CloseNormal, "bye")
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (h *Handler) writer(ctx context.Context, c *websocket.Conn, conn *service.Conn) {
	for {
		select {
		case <-ctx.Done():
			return
		case frame := <-conn.Outbox():
			wctx, cancel := context.WithTimeout(ctx, h.writeTimeout)
			err := c.Write(wctx, websocket.MessageText, frame)
			cancel()
			if err != nil {
				conn.Close(domain.CloseSlowConsumer, "write failed")
				return
			}
		}
	}
}

// activity is when the peer last proved it is alive: a pong or any frame.
type activity struct{ last atomic.Int64 }

func (a *activity) touch()                 { a.last.Store(time.Now().UnixNano()) }
func (a *activity) idleFor() time.Duration { return time.Since(time.Unix(0, a.last.Load())) }

// pinger sends a WebSocket ping every heartbeat; a peer silent for longer than the idle limit is closed with 4408 (a proper close
// frame, so the client knows why). One ping is in flight at a time.
func (h *Handler) pinger(ctx context.Context, c *websocket.Conn, conn *service.Conn, act *activity) {
	t := time.NewTicker(h.heartbeat)
	defer t.Stop()
	var inflight atomic.Bool
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if act.idleFor() > h.idle {
				conn.Close(domain.CloseIdle, "idle timeout")
				return
			}
			if inflight.CompareAndSwap(false, true) {
				go func() {
					defer inflight.Store(false)
					_ = c.Ping(ctx)
				}()
			}
		}
	}
}

type clientFrame struct {
	V    int             `json:"v"`
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

func (h *Handler) reader(ctx context.Context, c *websocket.Conn, conn *service.Conn, act *activity) {
	windowStart, frames := time.Now(), 0
	for {
		typ, data, err := c.Read(ctx)
		if err != nil {
			return
		}
		act.touch()
		if now := time.Now(); now.Sub(windowStart) >= time.Second {
			windowStart, frames = now, 0
		}
		if frames++; frames > h.frameRate {
			conn.Close(domain.CloseRateLimited, "rate limited")
			return
		}
		if typ != websocket.MessageText {
			h.reply(conn, domain.EventError, map[string]any{"code": "unsupported_frame", "message": "Hanya frame teks JSON yang didukung."})
			continue
		}
		var f clientFrame
		if err := json.Unmarshal(data, &f); err != nil || f.V != domain.Version {
			h.reply(conn, domain.EventError, map[string]any{"code": "invalid_frame", "message": "Frame tidak valid."})
			continue
		}
		h.handle(ctx, conn, f)
	}
}

func (h *Handler) reply(conn *service.Conn, typ string, data any) {
	if frame, err := h.hub.Encode(typ, data); err == nil && !conn.Deliver(frame) {
		conn.Close(domain.CloseSlowConsumer, "slow consumer")
	}
}

func (h *Handler) handle(ctx context.Context, conn *service.Conn, f clientFrame) {
	switch f.Type {
	case domain.FramePing:
		h.reply(conn, domain.EventPong, nil)
	case domain.FrameTyping:
		var d struct {
			ConversationID string `json:"conversation_id"`
			Typing         bool   `json:"typing"`
		}
		if json.Unmarshal(f.Data, &d) != nil || d.ConversationID == "" {
			h.reply(conn, domain.EventError, map[string]any{"code": "invalid_frame", "message": "Frame tidak valid."})
			return
		}
		other, err := h.chat.Counterpart(ctx, conn.Who, d.ConversationID)
		if err != nil {
			h.reply(conn, domain.EventError, map[string]any{"code": "conversation_not_found", "message": "Percakapan tidak ditemukan."})
			return
		}
		// Relayed, never stored. Only the other participant hears it.
		h.hub.Publish([]string{other}, domain.EventTyping, map[string]any{"conversation_id": d.ConversationID, "user_id": conn.Who.UserID, "typing": d.Typing})
	case domain.FrameRead:
		var d struct {
			ConversationID string `json:"conversation_id"`
			UpTo           string `json:"up_to_message_id"`
		}
		if json.Unmarshal(f.Data, &d) != nil || d.ConversationID == "" {
			h.reply(conn, domain.EventError, map[string]any{"code": "invalid_frame", "message": "Frame tidak valid."})
			return
		}
		if err := h.chat.MarkRead(ctx, conn.Who, d.ConversationID, d.UpTo); err != nil {
			h.reply(conn, domain.EventError, map[string]any{"code": "conversation_not_found", "message": "Percakapan tidak ditemukan."})
		}
	default:
		h.reply(conn, domain.EventError, map[string]any{"code": "unknown_type", "message": "Jenis frame tidak dikenal."})
	}
}

// announce sends the new socket the presence of its counterparts who are online.
func (h *Handler) announce(ctx context.Context, conn *service.Conn) {
	ids, err := h.chat.Counterparts(ctx, conn.Who)
	if err != nil {
		return
	}
	for _, id := range ids {
		if h.hub.Online(id) {
			h.reply(conn, domain.EventPresence, map[string]any{"user_id": id, "online": true, "last_seen_at": nil})
		}
	}
}

// presence tells a user's counterparts that they came online or went offline. last_seen_at stays null: there is no privacy
// preference yet that lets a user share it.
func (h *Handler) presence(who authctx.Principal, online bool) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		ids, err := h.chat.Counterparts(ctx, who)
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				slog.Warn("presence counterparts", "error", err)
			}
			return
		}
		h.hub.Publish(ids, domain.EventPresence, map[string]any{"user_id": who.UserID, "online": online, "last_seen_at": nil})
	}()
}
