package domain_test

import (
	"testing"

	"github.com/sangmul/medikmu-backend/internal/kiabook/domain"
)

func TestBandFor(t *testing.T) {
	for _, c := range []struct{ months, band int }{
		{0, 0}, {2, 0}, {3, 3}, {5, 3}, {6, 6}, {8, 6}, {9, 9}, {11, 9}, {12, 12}, {14, 12}, {15, 15}, {17, 15}, {18, 18}, {20, 18}, {21, 21}, {23, 21},
		{24, 24}, {26, 24}, {29, 24}, {30, 30}, {35, 30}, {36, 36}, {41, 36}, {42, 42}, {48, 48}, {54, 54}, {60, 60}, {66, 66}, {71, 66}, {72, 72}, {83, 72}, {84, 0}, {200, 0},
	} {
		if got := domain.BandFor(c.months); got != c.band {
			t.Errorf("%d months: band %d, want %d", c.months, got, c.band)
		}
	}
}

func TestBandLabelAndContent(t *testing.T) {
	for band, want := range map[int]string{3: "3 months", 9: "9 months", 12: "1 year", 18: "18 months", 24: "2 years", 30: "2 years 6 months", 36: "3 years", 66: "5 years 6 months", 72: "6 years"} {
		if band == 18 {
			want = "1 year 6 months"
		}
		if got := domain.BandLabel(band); got != want {
			t.Errorf("band %d: %q, want %q", band, got, want)
		}
	}
	if domain.BandCode(24) != "24_months" {
		t.Error("band code")
	}
	if got := len(domain.QuestionsFor(24)); got != 9 {
		t.Errorf("24-month questions: %d, want 9", got)
	}
	if q, band, ok := domain.FindQuestion("m24-09"); !ok || band != 24 || q.Text != "Can take off her own clothes?" {
		t.Errorf("find question: %v %d %v", q, band, ok)
	}
	if _, _, ok := domain.FindQuestion("m99-01"); ok {
		t.Error("unknown question found")
	}
	if len(domain.PlanItems) != 10 {
		t.Errorf("birth plan has %d items, want 10", len(domain.PlanItems))
	}
	seen := map[string]bool{}
	for _, it := range domain.PlanItems {
		if seen[it.ID] {
			t.Errorf("duplicate item %s", it.ID)
		}
		seen[it.ID] = true
	}
}
