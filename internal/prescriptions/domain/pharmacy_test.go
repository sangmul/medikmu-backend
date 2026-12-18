package domain_test

import (
	"slices"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/prescriptions/domain"
)

// allowed is the whole state machine; every pair not listed must be refused.
var allowed = map[[2]string]bool{
	{domain.StatusDraft, domain.StatusSigned}:                    true,
	{domain.StatusDraft, domain.StatusSentToPharmacy}:            true,
	{domain.StatusSigned, domain.StatusVoid}:                     true,
	{domain.StatusSentToPharmacy, domain.StatusPreparing}:        true,
	{domain.StatusSentToPharmacy, domain.StatusReturnedToDoctor}: true,
	{domain.StatusSentToPharmacy, domain.StatusVoid}:             true,
	{domain.StatusPreparing, domain.StatusReadyForPickup}:        true,
	{domain.StatusPreparing, domain.StatusReturnedToDoctor}:      true,
	{domain.StatusReadyForPickup, domain.StatusCollected}:        true,
	{domain.StatusReturnedToDoctor, domain.StatusSentToPharmacy}: true,
	{domain.StatusReturnedToDoctor, domain.StatusVoid}:           true,
}

func TestCanTransitionEveryPair(t *testing.T) {
	for _, from := range domain.Statuses {
		for _, to := range domain.Statuses {
			if got, want := domain.CanTransition(from, to), allowed[[2]string{from, to}]; got != want {
				t.Errorf("%s -> %s: got %v, want %v", from, to, got, want)
			}
		}
	}
	if domain.CanTransition("nonsense", domain.StatusVoid) || domain.CanTransition(domain.StatusDraft, "nonsense") {
		t.Error("unknown statuses never transition")
	}
}

func TestPharmacyRoles(t *testing.T) {
	cases := []struct {
		role                   string
		list, read, act, actPR bool
	}{
		{"doctor", true, false, false, false},
		{"admin", true, true, true, false},
		{"pharmacist", false, true, true, true},
		{"staff", false, true, true, false},
		{"nurse", false, false, false, false},
		{"finance", false, false, false, false},
	}
	for _, c := range cases {
		if got := domain.CanListPharmacies(c.role); got != c.list {
			t.Errorf("%s list: %v", c.role, got)
		}
		if got := domain.CanReadPharmacy(c.role); got != c.read {
			t.Errorf("%s read: %v", c.role, got)
		}
		if got := domain.CanActPharmacy(c.role, false); got != c.act {
			t.Errorf("%s act: %v", c.role, got)
		}
		if got := domain.CanActPharmacy(c.role, true); got != c.actPR {
			t.Errorf("%s act with pharmacist_required: %v", c.role, got)
		}
	}
}

func TestPharmacyStatusLists(t *testing.T) {
	for _, st := range append(slices.Clone(domain.DefaultQueue), domain.PharmacyStatuses...) {
		if !slices.Contains(domain.Statuses, st) {
			t.Errorf("unknown status %q", st)
		}
	}
	for _, hidden := range []string{domain.StatusDraft, domain.StatusSigned} {
		if slices.Contains(domain.PharmacyStatuses, hidden) {
			t.Errorf("a pharmacy must never see %s", hidden)
		}
	}
}
