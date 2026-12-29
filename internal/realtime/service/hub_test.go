package service

import (
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/realtime/domain"
)

func TestTicketsAreSingleUseAndExpire(t *testing.T) {
	now := time.Date(2026, 11, 28, 3, 0, 0, 0, time.UTC)
	tk := NewTickets(func() time.Time { return now }, 0)
	who := authctx.Principal{UserID: "u1", FacilityID: "f1", Role: "doctor"}

	tok, err := tk.Issue(who)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := tk.Redeem(tok); !ok || got != who {
		t.Fatalf("first use: %v %v", got, ok)
	}
	if _, ok := tk.Redeem(tok); ok {
		t.Error("a ticket works once")
	}

	tok, _ = tk.Issue(who)
	now = now.Add(domain.TicketTTL - time.Second)
	if _, ok := tk.Redeem(tok); !ok {
		t.Error("a ticket works until 30 s")
	}
	tok, _ = tk.Issue(who)
	now = now.Add(domain.TicketTTL)
	if _, ok := tk.Redeem(tok); ok {
		t.Error("an expired ticket is refused")
	}
	if _, ok := tk.Redeem("wst_unknown"); ok {
		t.Error("an unknown ticket is refused")
	}
	// Expired tickets that were never used are purged by the next Issue.
	_, _ = tk.Issue(who)
	now = now.Add(time.Minute)
	_, _ = tk.Issue(who)
	if len(tk.rows) != 1 {
		t.Errorf("rows after purge: %d", len(tk.rows))
	}
}

type recorder struct {
	mu     sync.Mutex
	closed []int
}

func (r *recorder) fn(code int, _ string) {
	r.mu.Lock()
	r.closed = append(r.closed, code)
	r.mu.Unlock()
}

func TestHubDeliversOnlyToNamedUsersAndLimits(t *testing.T) {
	h := NewHub(WithMaxConns(2), WithClock(func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) }))
	var rec recorder
	a1 := NewConn(authctx.Principal{UserID: "a"}, rec.fn)
	a2 := NewConn(authctx.Principal{UserID: "a"}, rec.fn)
	a3 := NewConn(authctx.Principal{UserID: "a"}, rec.fn)
	b := NewConn(authctx.Principal{UserID: "b"}, rec.fn)
	c := NewConn(authctx.Principal{UserID: "c"}, rec.fn)
	var presence []string
	h.OnPresence = func(who authctx.Principal, online bool) {
		presence = append(presence, who.UserID+map[bool]string{true: "+", false: "-"}[online])
	}
	for _, cn := range []*Conn{a1, a2, b, c} {
		if err := h.Add(cn); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.Add(a3); !errors.Is(err, domain.ErrTooManyConnections) {
		t.Errorf("third socket: %v", err)
	}
	h.Publish([]string{"a", "b"}, domain.EventMessageNew, map[string]any{"x": 1})
	for name, cn := range map[string]*Conn{"a1": a1, "a2": a2, "b": b} {
		select {
		case f := <-cn.Outbox():
			var e Envelope
			if err := json.Unmarshal(f, &e); err != nil || e.Type != "message.new" || e.V != 1 || e.ID == "" || e.TS != "2026-01-02T03:04:05Z" {
				t.Errorf("%s frame: %s %v", name, f, err)
			}
		default:
			t.Errorf("%s got nothing", name)
		}
	}
	select {
	case f := <-c.Outbox():
		t.Errorf("a third user received %s", f)
	default:
	}
	h.Remove(a1)
	h.Remove(a2)
	h.Remove(a2) // idempotent
	if h.Online("a") || h.Count("a") != 0 {
		t.Error("a is offline")
	}
	if want := []string{"a+", "b+", "c+", "a-"}; len(presence) != len(want) {
		t.Errorf("presence: %v", presence)
	}
	ids := map[string]bool{}
	for i := 0; i < 50; i++ {
		f, _ := h.Encode("x", nil)
		var e Envelope
		_ = json.Unmarshal(f, &e)
		if ids[e.ID] {
			t.Fatalf("duplicate id %s", e.ID)
		}
		ids[e.ID] = true
	}
}

func TestHubClosesSlowConsumer(t *testing.T) {
	h := NewHub()
	var rec recorder
	slow := NewConn(authctx.Principal{UserID: "s"}, rec.fn)
	if err := h.Add(slow); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < domain.SendBuffer+5; i++ {
		h.Publish([]string{"s"}, "typing", nil)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.closed) != 1 || rec.closed[0] != domain.CloseSlowConsumer {
		t.Errorf("closed: %v", rec.closed)
	}
	if h.Dropped.Load() == 0 {
		t.Error("drops are counted")
	}
}
