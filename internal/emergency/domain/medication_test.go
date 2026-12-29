package domain_test

import (
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/emergency/domain"
)

func TestObservedHours(t *testing.T) {
	start := time.Date(2026, 10, 21, 7, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time { x := start.Add(d); return &x }
	tests := []struct {
		name string
		c    domain.Case
		now  time.Time
		want int
	}{
		{"never observed", domain.Case{}, start, 1},
		{"just started", domain.Case{ObsStartedAt: &start}, start, 1},
		{"a started hour counts", domain.Case{ObsStartedAt: &start}, start.Add(61 * time.Minute), 2},
		{"exactly two hours", domain.Case{ObsStartedAt: &start}, start.Add(2 * time.Hour), 2},
		{"two hours ten", domain.Case{ObsStartedAt: &start}, start.Add(130 * time.Minute), 3},
		{"closed case counts to closing", domain.Case{ObsStartedAt: &start, ClosedAt: at(90 * time.Minute)}, start.Add(10 * time.Hour), 2},
		{"clock before start", domain.Case{ObsStartedAt: &start}, start.Add(-time.Minute), 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := domain.ObservedHours(tt.c, tt.now); got != tt.want {
				t.Errorf("got %d, want %d", got, tt.want)
			}
		})
	}
}
