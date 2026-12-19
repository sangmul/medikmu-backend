package domain

import (
	"errors"
	"testing"
)

func TestTransitionTable(t *testing.T) {
	statuses := []string{POAwaiting, PODraft, POSent, POPartly, POReceived, POClosed}
	// every action against every status: the allowed pairs are exactly the documented ones
	allowed := map[string][]string{
		ActSend: {PODraft}, ActConfirm: {POAwaiting}, ActReject: {POAwaiting}, ActDelete: {PODraft}, ActClose: {POSent, POPartly},
		ActReply: {POSent}, ActDecline: {POSent}, ActEdit: {PODraft, POAwaiting}, ActReceive: {POSent, POPartly},
	}
	if len(allowed) != len(Transitions) {
		t.Fatalf("the table has %d actions, the test %d", len(Transitions), len(allowed))
	}
	for action, ok := range allowed {
		tr, found := Transitions[action]
		if !found {
			t.Fatalf("no transition for %s", action)
		}
		for _, st := range statuses {
			want := false
			for _, a := range ok {
				want = want || a == st
			}
			if got := tr.Allows(st); got != want {
				t.Errorf("%s from %s: allowed=%v, want %v", action, st, got, want)
			}
		}
	}
	// a closed or received order never moves again
	for action, tr := range Transitions {
		if tr.Allows(POClosed) || tr.Allows(POReceived) {
			t.Errorf("%s must not start from a final status", action)
		}
	}
	var err error = &InvalidTransitionError{From: POClosed, To: POSent}
	var ite *InvalidTransitionError
	if !errors.As(err, &ite) || ite.From != POClosed {
		t.Error("InvalidTransitionError must unwrap")
	}
}

func TestDiscountFor(t *testing.T) {
	for _, c := range []struct {
		sub   int64
		pct   float64
		above int64
		want  int64
	}{{460000, 2, 5000000, 0}, {6000000, 2, 5000000, 120000}, {5000000, 2, 5000000, 0}, {5000001, 2.5, 5000000, 125000}, {100, 0, 0, 0}, {333, 10, 0, 33}, {335, 10, 0, 34}} {
		if got := DiscountFor(c.sub, c.pct, c.above); got != c.want {
			t.Errorf("DiscountFor(%d, %v, %d) = %d, want %d", c.sub, c.pct, c.above, got, c.want)
		}
	}
}

func TestReplyKindOf(t *testing.T) {
	lines := []POLine{{ProductID: "a", Qty: 20}, {ProductID: "b", Qty: 10}}
	for _, c := range []struct {
		name  string
		reply []ReplyLine
		want  string
	}{
		{"covers everything", []ReplyLine{{ProductID: "a", CanSupply: 20}, {ProductID: "b", CanSupply: 10}}, "full"},
		{"more than asked cannot happen but is still full", []ReplyLine{{ProductID: "a", CanSupply: 25}, {ProductID: "b", CanSupply: 10}}, "full"},
		{"one short", []ReplyLine{{ProductID: "a", CanSupply: 15}, {ProductID: "b", CanSupply: 10}}, "partial"},
		{"a line missing from the reply", []ReplyLine{{ProductID: "a", CanSupply: 20}}, "partial"},
		{"empty reply", nil, "partial"},
	} {
		if got := ReplyKindOf(lines, c.reply); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

func TestSuggestReorder(t *testing.T) {
	c := func(v int64) *int64 { return &v }
	got := SuggestReorder([]ReorderCandidate{
		{ProductID: "1", Name: "Ambroxol", SupplierID: "", Price: 10000, MinStock: 10, Sellable: 0},                                                   // no supplier: listed by name
		{ProductID: "2", Name: "Amoxicillin", SupplierID: "s1", SupplierName: "PBF A", Price: 28000, MinStock: 15, Sellable: 8, LatestCost: c(17000)}, // 30-8 = 22
		{ProductID: "3", Name: "Cetirizine", SupplierID: "s1", SupplierName: "PBF A", Price: 10000, MinStock: 10, Sellable: 5, OnOrder: 15},           // 20-5-15 = 0: skipped
		{ProductID: "4", Name: "Paracetamol", SupplierID: "s2", SupplierName: "PBF B", Price: 10000, MinStock: 10, Sellable: 2, OnOrder: 4},           // 20-2-4 = 14, cost 6500
	})
	if len(got.Unassigned) != 1 || got.Unassigned[0] != "Ambroxol" || len(got.Suggestions) != 2 {
		t.Fatalf("%+v", got)
	}
	a := got.Suggestions[0]
	if a.SupplierID != "s1" || len(a.Lines) != 1 || a.Lines[0].SuggestedQty != 22 || a.Lines[0].UnitCost != 17000 {
		t.Errorf("group 1: %+v", a)
	}
	if b := got.Suggestions[1].Lines[0]; b.SuggestedQty != 14 || b.UnitCost != 6500 || b.OnOrder != 4 {
		t.Errorf("group 2: %+v", b)
	}
}

func TestFormatRupiahAndTotals(t *testing.T) {
	for in, want := range map[int64]string{0: "Rp 0", 999: "Rp 999", 1000: "Rp 1.000", 374000: "Rp 374.000", 25000000: "Rp 25.000.000", -1500: "-Rp 1.500"} {
		if got := FormatRupiah(in); got != want {
			t.Errorf("FormatRupiah(%d) = %q, want %q", in, got, want)
		}
	}
	o := PurchaseOrder{Lines: []POLine{{Qty: 22, UnitCost: 17000}, {Qty: 10, UnitCost: 6100}}, Discount: 1000}
	if o.Subtotal() != 435000 || o.Total() != 434000 {
		t.Errorf("subtotal %d total %d", o.Subtotal(), o.Total())
	}
}
