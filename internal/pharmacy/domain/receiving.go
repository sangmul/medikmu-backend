package domain

import (
	"context"
	"errors"
	"time"
)

// Errors of goods receipt, delivery problems, credit notes and supplier invoices.
var (
	ErrReceiptLineNotOnOrder = errors.New("receipt line not on order")
	ErrNothingReceived       = errors.New("nothing received")
	ErrOverReceipt           = errors.New("over receipt")
	ErrDeliveryNotBooked     = errors.New("delivery not booked")
	ErrLineNotOnOrder        = errors.New("line not on order")
	ErrNothingMissing        = errors.New("nothing missing")
	ErrChoiceRequired        = errors.New("choice required")
	ErrPriceNotHigher        = errors.New("price not higher")
	ErrBatchRequired         = errors.New("batch required")
	ErrCreditNotFound        = errors.New("credit note not found")
	ErrCreditReceived        = errors.New("credit already received")
	ErrInvoiceNotFound       = errors.New("invoice not found")
	ErrInvoiceExists         = errors.New("invoice exists")
	ErrInvoicePaid           = errors.New("invoice already paid")
)

// Delivery problem types and the supplier's remedy for a short delivery.
const (
	ProblemShort        = "short"
	ProblemWrongProduct = "wrong_product"
	ProblemDamaged      = "damaged"
	ProblemShortExpiry  = "short_expiry"
	ProblemWrongPrice   = "wrong_price"
	ProblemColdChain    = "cold_chain"

	ChoiceCredit = "credit"
	ChoiceLater  = "later"
	ChoiceCancel = "cancel"

	CreditAsked    = "asked"
	CreditReceived = "received"
	InvoiceUnpaid  = "unpaid"
	InvoicePaid    = "paid"
)

// ProblemTitles is the title of each problem type, used in the quarantine reason and the message to the supplier.
var ProblemTitles = map[string]string{
	ProblemShort: "Pengiriman kurang", ProblemWrongProduct: "Produk salah", ProblemDamaged: "Rusak", ProblemShortExpiry: "Kedaluwarsa terlalu dekat",
	ProblemWrongPrice: "Harga tidak sesuai", ProblemColdChain: "Rantai dingin terputus",
}

// QuarantineProblem reports whether a problem type puts a batch from the order in quarantine.
func QuarantineProblem(t string) bool {
	return t == ProblemWrongProduct || t == ProblemDamaged || t == ProblemShortExpiry || t == ProblemColdChain
}

// ReceiptLine is one delivered line.
type ReceiptLine struct {
	ProductID string
	Received  int
	BatchNo   string
	Expiry    string
	Shelf     string
	Problem   string
}

// ReceiptInput is a delivery against an order.
type ReceiptInput struct {
	DeliveryNote string
	WitnessID    string
	Lines        []ReceiptLine
}

// Receipt is the delivery record.
type Receipt struct {
	At           time.Time
	DeliveryNote string
	By           Person
}

// ProblemInput is a reported delivery problem.
type ProblemInput struct {
	Type, ProductID, BatchID, Choice, Note string
	ChargedPrice                           *int64
}

// Problem is a stored delivery problem.
type Problem struct {
	ID, Type, ProductID, BatchID, Choice, Note, CreditID string
	Qty                                                  *int
	At                                                   time.Time
	By                                                   Person
}

// Credit is a supplier credit note.
type Credit struct {
	ID, Number, SupplierID, PONumber, ProductID, Reason, Status string
	Qty                                                         *int
	Amount                                                      int64
	AskedAt                                                     time.Time // the instant, for the cursor
	AskedDate, ReceivedDate                                     string    // YYYY-MM-DD in the facility's zone
}

// ProblemOutcome is what the store returns after a problem is recorded.
type ProblemOutcome struct {
	Problem      Problem
	Credit       *Credit
	Order        PurchaseOrder
	DeliveryNote string
	Missing      int
	BatchNo      string
}

// CreditQuery lists credit notes.
type CreditQuery struct {
	Status, SupplierID string
	Limit              int
	AfterAt            *time.Time // keyset position: the last row of the previous page
	AfterID            string
}

// Invoice is a supplier invoice.
type Invoice struct {
	ID, Number, SupplierID, PONumber, Status string
	Date, Due                                string
	Amount                                   int64
	Mismatch                                 *int64
	PaidOn                                   string
	Overdue                                  bool
	PaidBy                                   *Person
	CreatedAt                                time.Time
}

// InvoiceInput creates an invoice.
type InvoiceInput struct {
	SupplierID, Number, PONumber, Date, Due string
	Amount                                  int64
}

// InvoiceQuery lists invoices.
type InvoiceQuery struct {
	Status, SupplierID, DueBefore string
	Limit                         int
	AfterDue, AfterID             string // keyset position
}

// ReceivingStore persists receipts, problems, credit notes and invoices.
type ReceivingStore interface {
	// ReceiveOrder books a delivery in one transaction: batches, movements, the order lines and the order status.
	ReceiveOrder(ctx context.Context, facilityID, userID, today, poID string, in ReceiptInput, controlled bool) (PurchaseOrder, []Batch, Receipt, error)
	ReportProblem(ctx context.Context, facilityID, userID, today, poID string, in ProblemInput) (ProblemOutcome, error)
	ListCredits(ctx context.Context, facilityID string, q CreditQuery) ([]Credit, int64, error)
	ReceiveCredit(ctx context.Context, facilityID, userID, id string) (Credit, error)
	ListInvoices(ctx context.Context, facilityID, today string, q InvoiceQuery) ([]Invoice, int64, error)
	CreateInvoice(ctx context.Context, facilityID, userID, today string, in InvoiceInput) (Invoice, error)
	PayInvoice(ctx context.Context, facilityID, userID, today, id, paidOn, method, reference string) (Invoice, error)
}
