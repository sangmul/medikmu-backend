// Package auditlogtest provides a fake domain.Store for service and handler tests.
package auditlogtest

import (
	"context"
	"fmt"
	"sync"

	"github.com/sangmul/medikmu-backend/internal/auditlog/domain"
)

// Fake returns canned entries and records what it was asked. Real filtering is tested against Postgres.
type Fake struct {
	mu        sync.Mutex
	Entries   []domain.Entry
	LastList  domain.Filter
	LastAfter *domain.Cursor
	LastLimit int
	Events    []domain.NewEvent
}

func (f *Fake) List(_ context.Context, fl domain.Filter, after *domain.Cursor, limit int) ([]domain.Entry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.LastList, f.LastAfter, f.LastLimit = fl, after, limit
	out := f.Entries
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (f *Fake) Count(_ context.Context, fl domain.Filter, max int) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.LastList = fl
	if len(f.Entries) > max {
		return max + 1, nil
	}
	return len(f.Entries), nil
}

func (f *Fake) Stream(_ context.Context, _ domain.Filter, max int, fn func(domain.Entry) error) error {
	f.mu.Lock()
	rows := append([]domain.Entry(nil), f.Entries...)
	f.mu.Unlock()
	for i, e := range rows {
		if i >= max {
			break
		}
		if err := fn(e); err != nil {
			return err
		}
	}
	return nil
}

func (f *Fake) Insert(_ context.Context, e domain.NewEvent) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Events = append(f.Events, e)
	return fmt.Sprintf("e0000000-0000-4000-8000-%012d", len(f.Events)), nil
}
