// Package service is the realtime hub: the sockets of each user in this process, and delivery of events to them. Other modules
// publish through the Publish method (each declares its own small port), and nobody reaches into the hub's connections. With more
// than one API instance a Redis pub/sub channel per user (user:{id}) replaces the in-process fan-out; the Publish signature stays.
package service

import (
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/realtime/domain"
)

// Conn is one open socket as the hub sees it.
type Conn struct {
	Who  authctx.Principal
	send chan []byte
	// closeFn closes the socket with a code; set by the HTTP layer.
	closeFn func(code int, reason string)
	once    sync.Once
}

// NewConn makes a Conn whose Close calls closeFn once.
func NewConn(who authctx.Principal, closeFn func(code int, reason string)) *Conn {
	return &Conn{Who: who, send: make(chan []byte, domain.SendBuffer), closeFn: closeFn}
}

// Outbox is the channel the socket's writer drains.
func (c *Conn) Outbox() <-chan []byte { return c.send }

// Close closes the socket once.
func (c *Conn) Close(code int, reason string) {
	c.once.Do(func() {
		if c.closeFn != nil {
			c.closeFn(code, reason)
		}
	})
}

// Hub holds the connections.
type Hub struct {
	mu       sync.RWMutex
	conns    map[string]map[*Conn]struct{}
	now      func() time.Time
	seq      atomic.Uint64
	maxConns int
	// OnPresence is called (outside the lock) when a user's first socket opens or last one closes.
	OnPresence func(who authctx.Principal, online bool)
	// Metrics: no payloads, only counts.
	Connected atomic.Int64
	Published atomic.Int64
	Dropped   atomic.Int64
}

// Option customises a Hub.
type Option func(*Hub)

// WithClock replaces time.Now (tests).
func WithClock(now func() time.Time) Option { return func(h *Hub) { h.now = now } }

// WithMaxConns changes the per-user socket limit (tests).
func WithMaxConns(n int) Option { return func(h *Hub) { h.maxConns = n } }

// NewHub returns an empty hub.
func NewHub(opts ...Option) *Hub {
	h := &Hub{conns: map[string]map[*Conn]struct{}{}, now: time.Now, maxConns: domain.MaxConnsPerUser}
	for _, o := range opts {
		o(h)
	}
	return h
}

// Envelope is one frame sent to a client.
type Envelope struct {
	V    int    `json:"v"`
	Type string `json:"type"`
	ID   string `json:"id"`
	TS   string `json:"ts"`
	Data any    `json:"data,omitempty"`
}

// Encode builds the frame of an event. Ids are unique and increase within the process.
func (h *Hub) Encode(typ string, data any) ([]byte, error) {
	now := h.now().UTC()
	id := fmt.Sprintf("evt_%013x%06x", now.UnixMilli(), h.seq.Add(1)&0xffffff)
	return json.Marshal(Envelope{V: domain.Version, Type: typ, ID: id, TS: now.Format(time.RFC3339), Data: data})
}

// Add registers a socket. The user's limit is enforced here.
func (h *Hub) Add(c *Conn) error {
	h.mu.Lock()
	set := h.conns[c.Who.UserID]
	if len(set) >= h.maxConns {
		h.mu.Unlock()
		return domain.ErrTooManyConnections
	}
	first := len(set) == 0
	if set == nil {
		set = map[*Conn]struct{}{}
		h.conns[c.Who.UserID] = set
	}
	set[c] = struct{}{}
	h.mu.Unlock()
	h.Connected.Add(1)
	if first && h.OnPresence != nil {
		h.OnPresence(c.Who, true)
	}
	return nil
}

// Remove forgets a socket.
func (h *Hub) Remove(c *Conn) {
	h.mu.Lock()
	set := h.conns[c.Who.UserID]
	if _, ok := set[c]; !ok {
		h.mu.Unlock()
		return
	}
	delete(set, c)
	last := len(set) == 0
	if last {
		delete(h.conns, c.Who.UserID)
	}
	h.mu.Unlock()
	h.Connected.Add(-1)
	if last && h.OnPresence != nil {
		h.OnPresence(c.Who, false)
	}
}

// Online reports whether the user has a socket open on this instance.
func (h *Hub) Online(userID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.conns[userID]) > 0
}

// Count is the number of sockets a user has open.
func (h *Hub) Count(userID string) int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.conns[userID])
}

// Publish delivers an event to every socket of the given users. Only the users the caller names receive it: the caller (a module's
// service) has already decided who the participants are. A socket that cannot keep up is closed with 1013 rather than blocking
// the publisher.
func (h *Hub) Publish(userIDs []string, typ string, data any) {
	frame, err := h.Encode(typ, data)
	if err != nil {
		return
	}
	for _, id := range userIDs {
		h.SendFrame(id, frame)
	}
}

// SendFrame queues an encoded frame for the user's sockets.
func (h *Hub) SendFrame(userID string, frame []byte) {
	h.mu.RLock()
	set := h.conns[userID]
	targets := make([]*Conn, 0, len(set))
	for c := range set {
		targets = append(targets, c)
	}
	h.mu.RUnlock()
	for _, c := range targets {
		if c.Deliver(frame) {
			h.Published.Add(1)
		} else {
			h.Dropped.Add(1)
			c.Close(domain.CloseSlowConsumer, "slow consumer")
		}
	}
}

// Deliver queues a frame without blocking; false when the buffer is full.
func (c *Conn) Deliver(frame []byte) bool {
	select {
	case c.send <- frame:
		return true
	default:
		return false
	}
}

// Shutdown closes every socket with 1012 so clients reconnect with backoff.
func (h *Hub) Shutdown() {
	h.mu.RLock()
	var all []*Conn
	for _, set := range h.conns {
		for c := range set {
			all = append(all, c)
		}
	}
	h.mu.RUnlock()
	for _, c := range all {
		c.Close(domain.CloseRestart, "server restart")
	}
}
