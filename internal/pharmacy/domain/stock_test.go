package domain

import (
	"errors"
	"testing"
)

func c(v int64) *int64 { return &v }

func TestPlanFEFO(t *testing.T) {
	today := "2026-10-21"
	batches := []BatchStock{
		{ID: "e", BatchNo: "EXPIRED", Expiry: "2026-10-20", Received: "2026-01-01", Qty: 50},          // expired yesterday: skipped
		{ID: "h", BatchNo: "HELD", Expiry: "2026-11-01", Received: "2026-01-01", Qty: 50, Held: true}, // quarantined: skipped
		{ID: "z", BatchNo: "EMPTY", Expiry: "2026-11-02", Received: "2026-01-01", Qty: 0},             // nothing in it
		{ID: "b", BatchNo: "LATE", Expiry: "2027-08-31", Received: "2026-09-01", Qty: 8, UnitCost: c(17000)},
		{ID: "a", BatchNo: "SOON", Expiry: "2026-12-31", Received: "2026-10-01", Qty: 4, UnitCost: c(18000)},
		{ID: "d", BatchNo: "TODAY", Expiry: "2026-10-21", Received: "2026-10-02", Qty: 1}, // expires today: still sellable
	}
	for _, tc := range []struct {
		name      string
		need      int
		wantBatch []string
		wantQty   []int
		short     int
	}{
		{"earliest expiry first, today counts", 1, []string{"TODAY"}, []int{1}, 0},
		{"spills over to the next batch", 3, []string{"TODAY", "SOON"}, []int{1, 2}, 0},
		{"takes everything sellable", 13, []string{"TODAY", "SOON", "LATE"}, []int{1, 4, 8}, 0},
		{"reports the shortage", 20, []string{"TODAY", "SOON", "LATE"}, []int{1, 4, 8}, 7},
		{"nothing needed", 0, nil, nil, 0},
	} {
		picks, short := PlanFEFO(batches, tc.need, today)
		if short != tc.short || len(picks) != len(tc.wantBatch) {
			t.Errorf("%s: picks %+v short %d", tc.name, picks, short)
			continue
		}
		for i, p := range picks {
			if p.BatchNo != tc.wantBatch[i] || p.Qty != tc.wantQty[i] {
				t.Errorf("%s: pick %d = %s x%d", tc.name, i, p.BatchNo, p.Qty)
			}
		}
	}
	if got := Sellable(batches, today); got != 13 {
		t.Errorf("Sellable = %d, want 13", got)
	}
	// the same expiry is served by the older receipt first, then by id
	tie := []BatchStock{{ID: "2", BatchNo: "N", Expiry: "2027-01-01", Received: "2026-02-01", Qty: 5}, {ID: "1", BatchNo: "O", Expiry: "2027-01-01", Received: "2026-01-01", Qty: 5}}
	if picks, _ := PlanFEFO(tie, 1, today); picks[0].BatchNo != "O" {
		t.Errorf("tie break: %+v", picks)
	}
}

func TestBlendCost(t *testing.T) {
	for _, tc := range []struct {
		name     string
		oq       int
		oc       *int64
		aq       int
		nc, want *int64
	}{
		{"weighted", 4, c(17000), 24, c(17500), c(17429)}, // (68000+420000)/28 = 17428.57
		{"rounds half up", 1, c(10), 1, c(11), c(11)},     // 10.5 -> 11
		{"old cost missing uses the new", 5, nil, 5, c(900), c(900)},
		{"new cost missing keeps the old", 5, c(700), 5, nil, c(700)},
		{"both missing", 5, nil, 5, nil, nil},
		{"empty batch takes the new cost", 0, c(100), 10, c(200), c(200)},
	} {
		got := BlendCost(tc.oq, tc.oc, tc.aq, tc.nc)
		if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestShortageErrorMatches(t *testing.T) {
	var err error = &ShortageError{Items: []Shortage{{Name: "X", Need: 2, Have: 1}}}
	if !errors.Is(err, ErrInsufficientStock) {
		t.Error("a ShortageError must match ErrInsufficientStock")
	}
}
