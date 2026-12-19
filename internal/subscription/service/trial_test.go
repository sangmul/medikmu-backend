package service

import (
	"testing"

	"github.com/sangmul/medikmu-backend/internal/subscription/domain"
)

func TestTrialOf(t *testing.T) {
	for _, c := range []struct {
		name  string
		sub   domain.Subscription
		today string
		state string
		left  int
	}{
		{"day one", domain.Subscription{TrialStartedOn: "2026-11-20"}, "2026-11-20", "trial", 30},
		{"nine days in", domain.Subscription{TrialStartedOn: "2026-11-20"}, "2026-11-29", "trial", 21},
		{"last day", domain.Subscription{TrialStartedOn: "2026-11-20"}, "2026-12-20", "trial", 0},
		{"the day after", domain.Subscription{TrialStartedOn: "2026-11-20"}, "2026-12-21", "ended", 0},
		{"licensed", domain.Subscription{TrialStartedOn: "2026-01-01", LicencePaidOn: "2026-01-10"}, "2026-12-21", "licensed", 0},
	} {
		got := TrialOf(c.sub, c.today)
		if got.State != c.state || got.DaysLeft != c.left {
			t.Errorf("%s: %+v", c.name, got)
		}
	}
	if got := TrialOf(domain.Subscription{TrialStartedOn: "2026-11-20"}, "2026-11-29"); got.EndsOn != "2026-12-20" {
		t.Errorf("ends on %s", got.EndsOn)
	}
}
