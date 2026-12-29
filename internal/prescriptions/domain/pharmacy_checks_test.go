package domain_test

import (
	"testing"

	"github.com/sangmul/medikmu-backend/internal/prescriptions/domain"
)

func TestItemCount(t *testing.T) {
	five := 5
	tests := []struct {
		name string
		item domain.Item
		want int // 0 = nil
	}{
		{"explicit count wins", domain.Item{QuantityCount: &five, Quantity: "9 tablets"}, 5},
		{"leading integer", domain.Item{Quantity: "1 bottle (60 mL)"}, 1},
		{"no number", domain.Item{Quantity: "as needed"}, 0},
		{"empty", domain.Item{}, 0},
		{"zero", domain.Item{Quantity: "0 tablets"}, 0},
		{"an absurd number is no quantity", domain.Item{Quantity: "99999999999999999999 x"}, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.item.Count()
			if (got == nil) != (tc.want == 0) || (got != nil && *got != tc.want) {
				t.Fatalf("got %v want %d", got, tc.want)
			}
		})
	}
}
