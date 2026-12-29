// Package sms sends text messages through a small interface so modules never depend on a provider.
// Implementations: Log (development) and Memory (tests). A real provider (Twilio Verify, Zenziva, WhatsApp
// Business...) is one more Sender; none is chosen yet.
package sms

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
)

// Message is one text message. To is a canonical phone number (+62...).
type Message struct {
	To   string
	Body string
}

// Sender delivers messages. Implementations must not log bodies (they carry codes), except the development
// Log sender when explicitly asked to.
type Sender interface {
	Send(ctx context.Context, m Message) error
}

// Validate rejects an empty recipient or a recipient that is not a phone number.
func (m Message) Validate() error {
	if m.To == "" || strings.Trim(m.To, "+0123456789") != "" || strings.TrimSpace(m.Body) == "" {
		return errors.New("sms: invalid recipient or body")
	}
	return nil
}

// Log writes a line instead of sending. Recipient and body are logged only when LogBody is true, which the app
// sets only when APP_ENV=development so a developer can read OTP codes; never enable it with real users.
type Log struct{ LogBody bool }

// Send implements Sender.
func (l Log) Send(_ context.Context, m Message) error {
	if err := m.Validate(); err != nil {
		return err
	}
	if l.LogBody {
		slog.Warn("dev sms (not sent)", "to", m.To, "body", m.Body)
	} else {
		slog.Info("sms not sent (log sender)")
	}
	return nil
}

// Memory records messages for tests.
type Memory struct {
	mu   sync.Mutex
	Sent []Message
	Err  error // returned from Send when set
}

// Send implements Sender.
func (m *Memory) Send(_ context.Context, msg Message) error {
	if err := msg.Validate(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Err != nil {
		return m.Err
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
