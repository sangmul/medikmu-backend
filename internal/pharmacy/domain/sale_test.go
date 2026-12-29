package domain_test

import (
	"errors"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/pharmacy/domain"
)

func TestPriceSale(t *testing.T) {
	tests := []struct {
		name             string
		value            int64
		method           string
		paid             int64
		covered, billed  bool
		wantMethod       string
		total, pd, chg   int64
		wantErr          error
		wantValidationOn bool
	}{
		{name: "cash exact", value: 43000, method: "cash", paid: 43000, wantMethod: "cash", total: 43000, pd: 43000, chg: 0},
		{name: "cash over", value: 43000, method: "cash", paid: 100000, wantMethod: "cash", total: 43000, pd: 100000, chg: 57000},
		{name: "cash under", value: 43000, method: "cash", paid: 42999, wantErr: domain.ErrCashLessThanTotal},
		{name: "qris is paid exactly", value: 43000, method: "qris", paid: 5, wantMethod: "qris", total: 43000, pd: 43000},
		{name: "debit is paid exactly", value: 43000, method: "debit", wantMethod: "debit", total: 43000, pd: 43000},
		{name: "bpjs: nothing to pay, method ignored", value: 43000, method: "cash", paid: 1, covered: true, wantMethod: "bpjs"},
		{name: "visit bill: nothing paid here", value: 43000, method: "cash", paid: 99, billed: true, wantMethod: "visit_bill", total: 43000},
		{name: "both is invalid", value: 1, covered: true, billed: true, wantValidationOn: true},
		{name: "unknown method", value: 1, method: "barter", wantValidationOn: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m, total, paid, change, err := domain.PriceSale(tc.value, tc.method, tc.paid, tc.covered, tc.billed)
			var ve *domain.ValidationError
			switch {
			case tc.wantErr != nil:
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err %v", err)
				}
			case tc.wantValidationOn:
				if !errors.As(err, &ve) {
					t.Fatalf("err %v", err)
				}
			default:
				if err != nil || m != tc.wantMethod || total != tc.total || paid != tc.pd || change != tc.chg {
					t.Fatalf("got %s %d %d %d %v", m, total, paid, change, err)
				}
			}
		})
	}
}
