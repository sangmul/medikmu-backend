package sms

import (
	"context"
	"errors"
	"testing"
)

func TestMessageValidate(t *testing.T) {
	tests := []struct {
		name string
		m    Message
		ok   bool
	}{
		{"ok", Message{To: "+6281233445566", Body: "Kode 123456"}, true},
		{"digits only", Message{To: "081233445566", Body: "x"}, true},
		{"empty to", Message{Body: "x"}, false},
		{"letters in to", Message{To: "+62abc", Body: "x"}, false},
		{"header-like to", Message{To: "+62812\nBcc: x", Body: "x"}, false},
		{"empty body", Message{To: "+6281233445566", Body: "  "}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.m.Validate(); (err == nil) != tt.ok {
				t.Fatalf("Validate = %v, want ok=%v", err, tt.ok)
			}
		})
	}
}

func TestMemorySender(t *testing.T) {
	m := &Memory{}
	if err := m.Send(context.Background(), Message{To: "+6281", Body: "a"}); err != nil {
		t.Fatal(err)
	}
	if got := m.Messages(); len(got) != 1 || got[0].Body != "a" {
		t.Fatalf("messages: %+v", got)
	}
	if err := m.Send(context.Background(), Message{To: "bad", Body: "a"}); err == nil {
		t.Fatal("invalid message accepted")
	}
	m.Err = errors.New("provider down")
	if err := m.Send(context.Background(), Message{To: "+6281", Body: "b"}); err == nil || len(m.Messages()) != 1 {
		t.Fatalf("Err not returned: %v", err)
	}
}

func TestLogSenderNeverFailsForValidMessages(t *testing.T) {
	for _, l := range []Log{{}, {LogBody: true}} {
		if err := l.Send(context.Background(), Message{To: "+6281", Body: "Kode 1"}); err != nil {
			t.Fatalf("log sender: %v", err)
		}
	}
	if err := (Log{}).Send(context.Background(), Message{To: "", Body: "x"}); err == nil {
		t.Fatal("invalid message accepted")
	}
}
