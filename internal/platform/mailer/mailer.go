// Package mailer sends e-mail through a small interface so modules never depend on a provider.
// Implementations: SMTP (any provider's SMTP relay), Log (development), and Memory (tests).
package mailer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/smtp"
	"strings"
	"sync"
)

// Message is one plain-text e-mail.
type Message struct {
	To      string
	Subject string
	Body    string
}

// Mailer delivers messages. Implementations must not log bodies (they carry codes and tokens),
// except the development Log mailer when explicitly asked to.
type Mailer interface {
	Send(ctx context.Context, m Message) error
}

// Validate rejects header injection: addresses and subjects must be single-line.
func (m Message) Validate() error {
	if m.To == "" || strings.ContainsAny(m.To+m.Subject, "\r\n") {
		return errors.New("mailer: invalid recipient or subject")
	}
	return nil
}

// SMTP sends through an SMTP relay using STARTTLS when the server offers it.
type SMTP struct {
	Host, Port, User, Pass, From string
}

// Send implements Mailer.
func (s SMTP) Send(_ context.Context, m Message) error {
	if err := m.Validate(); err != nil {
		return err
	}
	var auth smtp.Auth
	if s.User != "" {
		auth = smtp.PlainAuth("", s.User, s.Pass, s.Host)
	}
	msg := "From: " + s.From + "\r\nTo: " + m.To + "\r\nSubject: " + m.Subject +
		"\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=UTF-8\r\n\r\n" + m.Body
	if err := smtp.SendMail(net.JoinHostPort(s.Host, s.Port), auth, s.From, []string{m.To}, []byte(msg)); err != nil {
		return fmt.Errorf("smtp send: %w", err)
	}
	return nil
}

// Log writes a line instead of sending. The body is logged only when LogBody is true, which the app sets
// only in development so a developer can read OTP codes; never enable it with real users.
type Log struct{ LogBody bool }

// Send implements Mailer.
func (l Log) Send(_ context.Context, m Message) error {
	if err := m.Validate(); err != nil {
		return err
	}
	if l.LogBody {
		slog.Warn("dev mail (not sent)", "to", m.To, "subject", m.Subject, "body", m.Body)
	} else {
		slog.Info("mail not sent (log mailer)", "subject", m.Subject)
	}
	return nil
}

// Memory records messages for tests.
type Memory struct {
	mu   sync.Mutex
	Sent []Message
	Err  error // returned from Send when set
}

// Send implements Mailer.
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
