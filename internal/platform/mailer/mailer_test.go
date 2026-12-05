package mailer_test

import (
	"context"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/platform/mailer"
)

func TestHeaderInjectionRejected(t *testing.T) {
	for _, m := range []mailer.Message{
		{To: "a@b.co\r\nBcc: x@y.z", Subject: "s"},
		{To: "a@b.co", Subject: "s\nBcc: x@y.z"},
		{To: "", Subject: "s"},
	} {
		if err := (mailer.Log{}).Send(context.Background(), m); err == nil {
			t.Errorf("accepted %+v", m)
		}
		if err := (&mailer.Memory{}).Send(context.Background(), m); err == nil {
			t.Errorf("memory accepted %+v", m)
		}
	}
}

func TestMemoryRecords(t *testing.T) {
	m := &mailer.Memory{}
	if err := m.Send(context.Background(), mailer.Message{To: "a@b.co", Subject: "hi", Body: "x"}); err != nil {
		t.Fatal(err)
	}
	if got := m.Messages(); len(got) != 1 || got[0].To != "a@b.co" {
		t.Fatalf("%+v", got)
	}
}
