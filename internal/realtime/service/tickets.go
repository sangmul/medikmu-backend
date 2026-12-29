package service

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sync"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
	"github.com/sangmul/medikmu-backend/internal/realtime/domain"
)

// Tickets are single-use, short-lived credentials for the socket, so a browser never puts its access token in a URL. Only a hash is
// kept, in this process (a ticket is redeemed within 30 s on the instance that issued it, or a load balancer that routes the
// ticket and the upgrade to the same instance; with several instances keep it in Redis).
type Tickets struct {
	mu   sync.Mutex
	rows map[[32]byte]ticket
	now  func() time.Time
	ttl  time.Duration
}

type ticket struct {
	who     authctx.Principal
	expires time.Time
}

// NewTickets returns an empty store. now and ttl default to time.Now and 30 s.
func NewTickets(now func() time.Time, ttl time.Duration) *Tickets {
	if now == nil {
		now = time.Now
	}
	if ttl <= 0 {
		ttl = domain.TicketTTL
	}
	return &Tickets{rows: map[[32]byte]ticket{}, now: now, ttl: ttl}
}

// TTL is the lifetime of a ticket.
func (t *Tickets) TTL() time.Duration { return t.ttl }

// Issue returns a new ticket for the caller.
func (t *Tickets) Issue(who authctx.Principal) (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("ticket: %w", err)
	}
	tok := "wst_" + hex.EncodeToString(raw[:])
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	for k, v := range t.rows { // purge what expired, so unused tickets do not pile up
		if !now.Before(v.expires) {
			delete(t.rows, k)
		}
	}
	t.rows[sha256.Sum256([]byte(tok))] = ticket{who: who, expires: now.Add(t.ttl)}
	return tok, nil
}

// Redeem consumes a ticket. A used, expired or unknown ticket gives ok=false.
func (t *Tickets) Redeem(tok string) (authctx.Principal, bool) {
	key := sha256.Sum256([]byte(tok))
	t.mu.Lock()
	defer t.mu.Unlock()
	row, ok := t.rows[key]
	if !ok {
		return authctx.Principal{}, false
	}
	delete(t.rows, key)
	if !t.now().Before(row.expires) {
		return authctx.Principal{}, false
	}
	return row.who, true
}
