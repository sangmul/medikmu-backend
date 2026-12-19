package service

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/sangmul/medikmu-backend/internal/family/domain"
	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// BPJSTTL is how long a check is reused before the integration is asked again.
const BPJSTTL = 24 * time.Hour

// BPJSCard is the stored card plus the last known status. Status fields are nil when the integration is not configured or has not
// answered yet.
type BPJSCard struct {
	Number     string
	HolderName string
	Class      int
	Active     *bool
	StatusText *string
	CheckedAt  *time.Time
	Source     string
}

func card(m domain.Member, st *domain.BPJSStatus) BPJSCard {
	c := BPJSCard{Number: m.BPJSNumber, HolderName: m.BPJSHolderName, Class: m.BPJSClass, Source: domain.BPJSSource}
	if st != nil {
		active, text, at := st.Active, st.Text, st.CheckedAt
		c.Active, c.StatusText, c.CheckedAt, c.Source = &active, &text, &at, st.Source
	}
	return c
}

// BPJS returns the card of an owned member. A status younger than 24 hours is reused; an older one is refreshed when the
// integration is configured, and if that fails the stale one (or nothing) is shown: this never fails the screen.
func (s *Service) BPJS(ctx context.Context, who authctx.Principal, id string) (BPJSCard, error) {
	m, err := s.Get(ctx, who, id)
	if err != nil {
		return BPJSCard{}, err
	}
	if m.BPJSNumber == "" {
		return BPJSCard{}, domain.ErrBPJSNotSet
	}
	if s.bpjsStore == nil {
		return card(m, nil), nil
	}
	hash := domain.NumberHash(m.BPJSNumber)
	cached, err := s.bpjsStore.GetBPJS(ctx, who.UserID, m.ID, hash)
	if err != nil {
		return BPJSCard{}, err
	}
	if cached != nil && s.now().Sub(cached.CheckedAt) < BPJSTTL {
		return card(m, cached), nil
	}
	if s.bpjs != nil {
		if fresh, err := s.refresh(ctx, who, m, hash); err == nil {
			return card(m, &fresh), nil
		}
	}
	return card(m, cached), nil
}

// CheckBPJS forces a refresh. 502 (ErrBPJSUnavailable) when there is no integration or it fails.
func (s *Service) CheckBPJS(ctx context.Context, who authctx.Principal, id string) (BPJSCard, error) {
	m, err := s.Get(ctx, who, id)
	if err != nil {
		return BPJSCard{}, err
	}
	if m.BPJSNumber == "" {
		return BPJSCard{}, domain.ErrBPJSNotSet
	}
	if s.bpjs == nil || s.bpjsStore == nil {
		return BPJSCard{}, domain.ErrBPJSUnavailable
	}
	fresh, err := s.refresh(ctx, who, m, domain.NumberHash(m.BPJSNumber))
	if err != nil {
		return BPJSCard{}, domain.ErrBPJSUnavailable
	}
	return card(m, &fresh), nil
}

// refresh asks the integration and stores the answer. The card number is never logged.
func (s *Service) refresh(ctx context.Context, who authctx.Principal, m domain.Member, hash []byte) (domain.BPJSStatus, error) {
	res, err := s.bpjs.Check(ctx, m.BPJSNumber)
	if err != nil {
		slog.Warn("bpjs check failed", "family_member_id", m.ID)
		return domain.BPJSStatus{}, fmt.Errorf("bpjs check: %w", err)
	}
	st := domain.BPJSStatus{Active: res.Active, Text: res.Text, Source: domain.BPJSSource, CheckedAt: s.now().UTC()}
	if err := s.bpjsStore.SaveBPJS(ctx, who.UserID, m.ID, hash, st); err != nil {
		return domain.BPJSStatus{}, err
	}
	return st, nil
}

// BPJSStatuses returns the cached status of each of the caller's members that has a current one (member id -> status), for the
// inline `bpjs.active` of the family endpoints. It never calls the integration.
func (s *Service) BPJSStatuses(ctx context.Context, who authctx.Principal) (map[string]domain.BPJSStatus, error) {
	if s.bpjsStore == nil || who.UserID == "" {
		return nil, nil
	}
	return s.bpjsStore.BPJSStatuses(ctx, who.UserID)
}
