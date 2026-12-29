// Package push delivers mobile and web push notifications through a small interface so modules never depend on a
// provider. Implementations: FCM (Firebase Cloud Messaging HTTP v1, stdlib only), Noop (no credentials) and Memory (tests).
//
// Payloads must stay generic: a kind and a short title, never a name, diagnosis or result value.
package push

import (
	"context"
	"errors"
	"sync"
)

// ErrUnregistered means the provider no longer knows the token; the caller should delete it.
var ErrUnregistered = errors.New("push token is not registered")

// Message is one push to one device.
type Message struct {
	Token string
	Title string
	Body  string
	Data  map[string]string // small routing hints (kind, notification id)
}

// Sender delivers a message. Implementations must never log the token or the payload.
type Sender interface {
	Send(ctx context.Context, m Message) error
}

// Noop drops every message. It is used when no credentials are configured.
type Noop struct{}

// Send implements Sender.
func (Noop) Send(context.Context, Message) error { return nil }

// Memory records messages for tests. Err, when set for a token, is returned for it.
type Memory struct {
	mu   sync.Mutex
	Sent []Message
	Errs map[string]error
}

// Send implements Sender.
func (m *Memory) Send(_ context.Context, msg Message) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.Errs[msg.Token]; err != nil {
		return err
	}
	m.Sent = append(m.Sent, msg)
	return nil
}

// Messages returns a copy of what was sent.
func (m *Memory) Messages() []Message {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Message(nil), m.Sent...)
}
