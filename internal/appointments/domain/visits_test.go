package domain_test

import (
	"slices"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/appointments/domain"
)

// TestStateMachine checks every one of the 64 (from, to) pairs against the allowed list of the issue, so a transition
// can neither be added nor dropped by accident.
func TestStateMachine(t *testing.T) {
	allowed := map[string][]string{
		"booked":        {"waiting", "cancelled", "no_show"},
		"waiting":       {"in_room", "booked", "cancelled"},
		"in_room":       {"at_lab", "done", "waiting"},
		"at_lab":        {"back_from_lab", "in_room", "done"},
		"back_from_lab": {"in_room", "done"},
		"done":          {},
		"cancelled":     {},
		"no_show":       {},
	}
	pairs := 0
	for _, from := range domain.Statuses {
		for _, to := range domain.Statuses {
			pairs++
			want := slices.Contains(allowed[from], to)
			if got := domain.CanTransition(from, to); got != want {
				t.Errorf("CanTransition(%s, %s) = %v, want %v", from, to, got, want)
			}
		}
	}
	if pairs != 64 {
		t.Fatalf("checked %d pairs", pairs)
	}
	if domain.CanTransition("nonsense", "waiting") || domain.CanTransition("booked", "nonsense") {
		t.Error("unknown statuses must not transition")
	}
}

func TestTerminalStatusesNeverMove(t *testing.T) {
	for _, from := range []string{"done", "cancelled", "no_show"} {
		for _, to := range domain.Statuses {
			if domain.CanTransition(from, to) {
				t.Errorf("%s must be terminal, but moves to %s", from, to)
			}
		}
		for _, list := range [][]string{domain.CallFrom, domain.BackFromLabFrom, domain.CompleteFrom} {
			if slices.Contains(list, from) {
				t.Errorf("%s must not be a source of a dedicated action", from)
			}
		}
	}
}

func TestDedicatedActionSources(t *testing.T) {
	tests := []struct {
		name string
		got  []string
		want []string
	}{
		{"call", domain.CallFrom, []string{"waiting", "back_from_lab", "at_lab", "in_room"}},
		{"back from lab", domain.BackFromLabFrom, []string{"at_lab"}},
		{"complete", domain.CompleteFrom, []string{"in_room", "waiting", "at_lab", "back_from_lab"}},
	}
	for _, tt := range tests {
		if len(tt.got) != len(tt.want) {
			t.Errorf("%s: %v, want %v", tt.name, tt.got, tt.want)
			continue
		}
		for _, w := range tt.want {
			if !slices.Contains(tt.got, w) {
				t.Errorf("%s: missing %s", tt.name, w)
			}
		}
	}
	// Never from booked: the patient has not checked in.
	for _, list := range [][]string{domain.CallFrom, domain.BackFromLabFrom, domain.CompleteFrom} {
		if slices.Contains(list, "booked") {
			t.Errorf("booked must not be a source: %v", list)
		}
	}
}

func TestRoleRules(t *testing.T) {
	tests := []struct {
		role                                      string
		call, complete, correct, configure, ownly bool
	}{
		{"admin", true, true, true, true, false},
		{"doctor", true, true, true, false, true},
		{"nurse", true, false, false, false, false},
		{"staff", false, false, true, false, false},
		{"patient", false, false, false, false, false},
	}
	for _, tt := range tests {
		if domain.CanCall(tt.role) != tt.call || domain.CanComplete(tt.role) != tt.complete ||
			domain.CanCorrectStatus(tt.role) != tt.correct || domain.CanConfigureCalls(tt.role) != tt.configure ||
			domain.OwnVisitsOnly(tt.role) != tt.ownly {
			t.Errorf("role %s: unexpected rules", tt.role)
		}
	}
}
