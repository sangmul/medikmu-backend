package service

import (
	"context"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
)

const saleID = "00000000-0000-4000-8000-0000000000c1"

// The "pay consultation and lab at the clinic cashier" note only makes sense where a clinic cashier exists.
func TestReceiptFooterNoteDependsOnKindAndBilling(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name    string
		kind    string
		billing string // "" = never saved (defaults to separate)
		source  string
		method  string
		want    bool
	}{
		{"clinic, default billing", "clinic", "", domain.SourcePrescription, "cash", true},
		{"clinic, separate", "clinic", domain.BillingSeparate, domain.SourcePrescription, "cash", true},
		{"clinic, combined", "clinic", domain.BillingCombined, domain.SourcePrescription, "cash", false},
		{"clinic, charged to the visit bill", "clinic", domain.BillingSeparate, domain.SourcePrescription, domain.MethodVisitBill, false},
		{"clinic, counter sale", "clinic", domain.BillingSeparate, domain.SourceCounter, "cash", false},
		{"standalone pharmacy, default billing", "pharmacy", "", domain.SourcePrescription, "cash", false},
		{"standalone pharmacy, separate", "pharmacy", domain.BillingSeparate, domain.SourcePrescription, "cash", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, f, _ := newSvc()
			f.kinds[facA] = c.kind
			if c.billing != "" {
				f.billing[facA] = c.billing
			}
			f.sales = map[string]domain.Sale{saleID: {ID: saleID, Source: c.source, Method: c.method,
				Returns: []domain.SaleReturn{{ID: "r1"}, {ID: "r2"}}}}
			rc, err := s.SaleReceipt(ctx, who(facA, PH), saleID)
			if err != nil {
				t.Fatal(err)
			}
			if got := rc.FooterNote != ""; got != c.want {
				t.Errorf("footer note present = %v, want %v (%q)", got, c.want, rc.FooterNote)
			}
			if len(rc.Sale.Returns) != 2 {
				t.Errorf("receipt carries %d returns, want 2", len(rc.Sale.Returns))
			}
		})
	}
}
