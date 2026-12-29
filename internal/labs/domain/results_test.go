package domain_test

import (
	"math"
	"testing"
	"time"

	"github.com/sangmul/medikmu-backend/internal/labs/domain"
)

func TestValueFlag(t *testing.T) {
	for _, tc := range []struct {
		name         string
		v, low, high float64
		want         string
	}{
		{"below", 10.9, 11, 14, "low"},
		{"at the low limit is normal", 11, 11, 14, "normal"},
		{"inside", 12.5, 11, 14, "normal"},
		{"at the high limit is normal", 14, 11, 14, "normal"},
		{"above", 14.01, 11, 14, "high"},
		{"zero low limit", 0, 0, 5, "normal"},
		{"zero is low when the range starts above it", 0, 4, 7, "low"},
		{"far above", 312, 150, 150.5, "high"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := domain.ValueFlag(tc.v, tc.low, tc.high); got != tc.want {
				t.Errorf("ValueFlag(%v, %v, %v) = %s, want %s", tc.v, tc.low, tc.high, got, tc.want)
			}
		})
	}
}

func TestResultFlag(t *testing.T) {
	v := func(flags ...string) []domain.Value {
		var out []domain.Value
		for _, f := range flags {
			out = append(out, domain.Value{Flag: f})
		}
		return out
	}
	for _, tc := range []struct {
		name       string
		values     []domain.Value
		assessment string
		want       string
	}{
		{"all normal", v("normal", "normal"), "", "normal"},
		{"one low", v("normal", "low"), "", "abnormal"},
		{"one high", v("high", "normal"), "", "abnormal"},
		{"values beat the assessment (all normal)", v("normal"), "abnormal", "normal"},
		{"values beat the assessment (one low)", v("low"), "normal", "abnormal"},
		{"assessment only, abnormal", nil, "abnormal", "abnormal"},
		{"assessment only, normal", nil, "normal", "normal"},
		{"nothing: a document without a reading", nil, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := domain.ResultFlag(tc.values, tc.assessment); got != tc.want {
				t.Errorf("ResultFlag = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestValidNumber(t *testing.T) {
	for v, want := range map[float64]bool{0: true, 10.1: true, 1e9: true, -0.1: false, math.NaN(): false, math.Inf(1): false, math.Inf(-1): false} {
		if got := domain.ValidNumber(v); got != want {
			t.Errorf("ValidNumber(%v) = %v", v, got)
		}
	}
}

func TestResultRolesAndTabs(t *testing.T) {
	for role, want := range map[string][4]bool{ // read, enter internal, upload outside, review
		"doctor": {true, false, false, true}, "nurse": {true, true, true, false}, "admin": {true, true, true, false},
		"staff": {false, false, true, false}, "pharmacist": {false, false, false, false}, "finance": {false, false, false, false},
	} {
		got := [4]bool{domain.CanReadResults(role), domain.CanEnterResult(role), domain.CanUploadExternal(role), domain.CanReview(role)}
		if got != want {
			t.Errorf("%s: %v, want %v", role, got, want)
		}
	}
	now := time.Now()
	rev := now
	for _, tc := range []struct {
		name string
		r    domain.Result
		in   map[string]bool
	}{
		{"waiting", domain.Result{Status: "waiting_for_sample"}, map[string]bool{"all": true, "pending": true}},
		{"sent", domain.Result{Status: "sent_external"}, map[string]bool{"all": true, "pending": true}},
		{"new document", domain.Result{Status: "resulted"}, map[string]bool{"all": true, "to_review": true}},
		{"abnormal", domain.Result{Status: "resulted", Flag: "abnormal"}, map[string]bool{"all": true, "to_review": true, "abnormal": true}},
		{"reviewed abnormal shows as reviewed", domain.Result{Status: "resulted", Flag: "abnormal", ReviewedAt: &rev}, map[string]bool{"all": true, "reviewed": true}},
		{"cancelled is in no tab", domain.Result{Status: "cancelled"}, map[string]bool{}},
	} {
		for _, f := range domain.ResultFilters {
			if got := tc.r.Matches(f); got != tc.in[f] {
				t.Errorf("%s in %s: %v", tc.name, f, got)
			}
		}
	}
}
