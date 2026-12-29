package domain

import (
	"context"
	"errors"
	"time"

	"github.com/sangmul/medikmu-backend/internal/platform/authctx"
)

// Sale sources and payment methods.
const (
	SourceCounter      = "counter"
	SourcePrescription = "prescription"

	MethodCash      = "cash"
	MethodQRIS      = "qris"
	MethodDebit     = "debit"
	MethodBPJS      = "bpjs"
	MethodVisitBill = "visit_bill"

	// Collection relations.
	RelationPatient = "patient_or_guardian"
	RelationOther   = "other"
)

// Limits.
const (
	MaxFeeLabelRunes = 120
	MaxFees          = 20
	MaxBillingNote   = 300
	MinCollectorName = 3
	MaxCollectorName = 200
	MaxFeeAmount     = 1_000_000_000
)

// Errors of the hand-over.
var (
	ErrRxNotFound           = errors.New("prescription not found")
	ErrCollectorIDUnchecked = errors.New("collector id unchecked")
	ErrCashLessThanTotal    = errors.New("cash less than total")
	ErrVisitNotFound        = errors.New("visit not found")
	ErrVisitBillPaid        = errors.New("visit bill paid")
	ErrSaleNotFound         = errors.New("sale not found")
)

// SaleItem is a medicine line of a sale at the price it was sold at.
type SaleItem struct {
	ProductID, Name, Strength, Unit string
	Qty                             int
	UnitPrice                       int64
}

// SaleFee is a free-form fee (a compound, an unlisted medicine).
type SaleFee struct {
	Label  string
	Amount int64
}

// SaleAllocation is a quantity taken from one batch.
type SaleAllocation struct {
	ProductID, BatchID, BatchNo, Expiry string
	Qty                                 int
	UnitCost                            *int64
	Returned                            int
}

// Sale is a hand-over with money (or a BPJS claim, or a visit bill line) attached.
type Sale struct {
	ID, Number, Source, PrescriptionID, RxNumber string
	At                                           time.Time
	Customer, Method                             string
	Items                                        []SaleItem
	Fees                                         []SaleFee
	Value, Total, Paid, Change                   int64
	BPJSCovered                                  bool
	BillingNote                                  string
	Cost                                         int64
	CostKnown                                    bool
	Allocations                                  []SaleAllocation
	VisitBillLineID                              string
	ServedByID, ServedByName                     string
	PatientID                                    string
	// Derived from the returns.
	State      string
	Refunded   int64
	Returns    []SaleReturn
	Returnable []Returnable
}

// SaleInput is what the store writes in the hand-over's transaction. Lines are matched, priced products; the store
// reads names and prices again from the catalogue under the same transaction, so the sale holds what was sold.
type SaleInput struct {
	Source, PrescriptionID, RxNumber, Customer, Method string
	PatientID                                          string // a prescription sale: for the medical-read audit
	Lines                                              []Line
	Fees                                               []SaleFee
	Paid                                               int64
	Covered                                            bool
	Billed                                             bool
	BillingNote                                        string
	WitnessID                                          string
	Today                                              string
	// OnNumber is called with the new sale number, before the sale is stored, to book a visit bill line; the line id it
	// returns is kept on the sale.
	OnNumber func(ctx context.Context, number string, value int64) (lineID string, err error)
	// NoSale records the stock only (an unpriced compound): no sale row.
	NoSale bool
}

// SaleStore is the store side of sales.
type SaleStore interface {
	// CompleteSale deducts stock (FEFO, witness on controlled movements), writes the sale and its children, in one transaction;
	// inside the transaction a context carries (a prescription hand-over) it joins that one. *ShortageError when stock is short.
	CompleteSale(ctx context.Context, facilityID, userID string, in SaleInput) (Sale, bool, error)
	GetSale(ctx context.Context, facilityID, id string) (Sale, error)
	ListSales(ctx context.Context, facilityID string, q SaleQuery) ([]SaleRow, SaleTotals, error)
	// CreateReturn books a return against a sale and, with restock, puts the units back on the batches they came from.
	CreateReturn(ctx context.Context, facilityID, userID, saleID string, in ReturnInput) (SaleReturn, error)
	// SellableProducts returns the active products of the facility by id (name, rx-only, controlled), for a counter cart.
	CartProducts(ctx context.Context, facilityID string, ids []string) (map[string]CartProduct, error)
	// ControlledIn says which of the products are controlled.
	ControlledIn(ctx context.Context, facilityID string, productIDs []string) (map[string]bool, error)
}

// --- ports to the other modules ---

// RxView is a prescription as the hand-over needs it.
type RxView struct {
	ID, Number, Status, PatientID, PatientName, VisitID, PrescriberFacilityID string
	BPJS                                                                      bool
	Items                                                                     []RxItem
}

// RxCollect is who takes the medicine.
type RxCollect struct {
	Relation  string // patient_or_guardian | other
	Name      string // other only
	IDChecked bool
}

// RxCollected is the prescription after the hand-over.
type RxCollected struct{ ID, Status, CollectedBy string }

// RxDesk is the prescriptions module as the pickup desk sees it. Errors are translated to this package's.
type RxDesk interface {
	Get(ctx context.Context, who authctx.Principal, id string) (RxView, error)
	// Collect marks the prescription collected. The hook runs first, under the prescription's row lock and inside its
	// transaction (the context carries it); an error from the hook aborts everything.
	Collect(ctx context.Context, who authctx.Principal, id string, in RxCollect, hook func(ctx context.Context, rx RxView) error) (RxCollected, error)
}

// VisitBilling is the billing module as the pickup desk sees it.
type VisitBilling interface {
	// Charge adds a medicine line to the visit's bill. Repeating the same sourceID adds nothing and returns the same line.
	// ErrVisitNotFound when the visit has no bill, ErrVisitBillPaid when it is paid.
	Charge(ctx context.Context, facilityID, visitID, sourceID, label, ref, note string, amount int64, covered bool) (lineID string, err error)
	// Status is the visit's bill status ("" when there is no bill).
	Status(ctx context.Context, facilityID, visitID string) (string, error)
}

// Letterhead is the pharmacy's identity on a receipt.
type Letterhead struct{ Name, Address, Phone, License string }

// Identity gives the letterhead of a facility.
type Identity interface {
	Letterhead(ctx context.Context, facilityID string) (Letterhead, error)
}

// PriceSale applies the money rules to the value of a sale and returns the stored method, what the patient owes, what was
// paid and the change. BPJS: the patient pays nothing and the value stays as a claim. A visit bill: nothing is paid here.
// Cash needs paid >= total; QRIS and debit are paid exactly.
func PriceSale(value int64, method string, paid int64, covered, billed bool) (string, int64, int64, int64, error) {
	switch {
	case covered && billed:
		return "", 0, 0, 0, &ValidationError{Fields: map[string]string{"payment": "pilih ditanggung BPJS atau ditagihkan ke kunjungan, tidak keduanya"}}
	case covered:
		return MethodBPJS, 0, 0, 0, nil
	case billed:
		return MethodVisitBill, value, 0, 0, nil
	}
	switch method {
	case MethodCash:
		if paid < value {
			return "", 0, 0, 0, ErrCashLessThanTotal
		}
		return MethodCash, value, paid, paid - value, nil
	case MethodQRIS, MethodDebit:
		return method, value, value, 0, nil
	}
	return "", 0, 0, 0, &ValidationError{Fields: map[string]string{"method": "harus cash, qris, atau debit"}}
}
