// Package domain holds the accounting module (#45): the chart of accounts, the journal (derived on a cash basis from paid bills,
// closed days and paid claims, plus stored manual entries and reversals), reports, day closes and BPJS claims. Money is integer
// rupiah everywhere; there is no floating point in the books.
package domain

import (
	"context"
	"errors"
	"time"
)

// Errors. Handlers map them to HTTP statuses.
var (
	ErrForbidden          = errors.New("forbidden")
	ErrEntryNotFound      = errors.New("entry not found")
	ErrAlreadyReversed    = errors.New("already reversed")
	ErrMonthLocked        = errors.New("month locked")
	ErrDayAlreadyClosed   = errors.New("day already closed")
	ErrClaimNotFound      = errors.New("claim not found")
	ErrItemAlreadyClaimed = errors.New("item already claimed")
	ErrInvalidTransition  = errors.New("invalid transition")
	ErrInvalidCursor      = errors.New("invalid cursor")
)

// ValidationError lists invalid fields. Code overrides the API code (default invalid_request); Status is 0 for 422.
type ValidationError struct {
	Fields map[string]string
	Code   string
}

func (e *ValidationError) Error() string { return "validation failed" }

// Account types.
const (
	TypeAsset     = "asset"
	TypeLiability = "liability"
	TypeEquity    = "equity"
	TypeRevenue   = "revenue"
	TypeExpense   = "expense"
)

// Account codes the derivation uses.
const (
	Cash            = "1100"
	Clearing        = "1110"
	Bank            = "1120"
	ReceivableBPJS  = "1200"
	InventoryMeds   = "1300"
	PayableSupplier = "2100"
	DoctorPayable   = "2200"
	TaxPayable      = "2300"
	Capital         = "3000"
	RevConsult      = "4100"
	RevLab          = "4200"
	RevMedicine     = "4300"
	RevOther        = "4400"
	CostMedicines   = "5100"
	PaymentFees     = "5200"
	OtherCosts      = "5300"
	DoctorFees      = "5400"
	CashShortOver   = "5900"
)

// Account is one line of the chart.
type Account struct{ Code, Name, Type string }

// Accounts is the static chart shared by every facility kind.
var Accounts = []Account{
	{Cash, "Cash on hand", TypeAsset},
	{Clearing, "Payment clearing (QRIS and card)", TypeAsset},
	{Bank, "Bank", TypeAsset},
	{ReceivableBPJS, "Receivables: BPJS and insurers", TypeAsset},
	{InventoryMeds, "Inventory: medicines", TypeAsset},
	{PayableSupplier, "Accounts payable: suppliers", TypeLiability},
	{DoctorPayable, "Doctor fees payable", TypeLiability},
	{TaxPayable, "Tax payable: PPh 21 (estimate)", TypeLiability},
	{Capital, "Owner's capital", TypeEquity},
	{RevConsult, "Revenue: consultations", TypeRevenue},
	{RevLab, "Revenue: lab and procedures", TypeRevenue},
	{RevMedicine, "Revenue: medicines", TypeRevenue},
	{RevOther, "Revenue: letters and other", TypeRevenue},
	{CostMedicines, "Cost of medicines sold", TypeExpense},
	{PaymentFees, "Payment fees", TypeExpense},
	{OtherCosts, "Salaries, rent and other costs", TypeExpense},
	{DoctorFees, "Doctor fees", TypeExpense},
	{CashShortOver, "Cash short or over", TypeExpense},
}

// AccountByCode looks an account up.
func AccountByCode(code string) (Account, bool) {
	for _, a := range Accounts {
		if a.Code == code {
			return a, true
		}
	}
	return Account{}, false
}

// Journal sources.
const (
	SourceVisitBills    = "visit_bills"
	SourcePharmacySales = "pharmacy_sales"
	SourceSupplierBills = "supplier_bills"
	SourceDayClose      = "day_close"
	SourceBPJSClaims    = "bpjs_claims"
	SourceStockCount    = "stock_count"
	SourceDoctorPay     = "doctor_pay"
	SourceTax           = "tax"
	SourceManual        = "manual"
)

// Sources lists every valid source filter.
var Sources = []string{SourceVisitBills, SourcePharmacySales, SourceSupplierBills, SourceDayClose, SourceBPJSClaims, SourceStockCount, SourceDoctorPay, SourceTax, SourceManual}

// Fee rates of the payment methods, in parts per thousand (QRIS 0.7 %, card 1.5 %).
const (
	QRISRatePermille = 7
	CardRatePermille = 15
	// CashDifferenceLimit is the day-close difference (rupiah) from which the close needs a review.
	CashDifferenceLimit = 50_000
	MaxRangeDays        = 366
	DateLayout          = "2006-01-02"
	MinMemo             = 3
	MaxMemo             = 200
	MaxRef              = 60
	MaxEntryAmount      = 100_000_000_000
	DefaultLimit        = 50
	MaxLimit            = 200
)

// Line is one side of an entry.
type Line struct {
	Account       string
	Debit, Credit int64
}

// Entry is one journal entry. ID is "<source>:<source id>" for derived entries and "manual:<uuid>" for stored ones.
type Entry struct {
	ID       string
	At       time.Time
	Source   string
	Ref      string
	Memo     string
	Auto     bool
	Reverses string
	Lines    []Line
}

// Sums returns the total debit and credit of the entry.
func (e Entry) Sums() (debit, credit int64) {
	for _, l := range e.Lines {
		debit += l.Debit
		credit += l.Credit
	}
	return
}

// BillLine is the part of a bill line the books need.
type BillLine struct {
	Kind    string
	Amount  int64
	Covered bool
}

// PaidBill is a paid bill as the books see it.
type PaidBill struct {
	ID, Number, PatientName, PatientID, VisitID, Date string
	PaidAt                                            time.Time
	Method                                            string
	Lines                                             []BillLine
}

// Totals returns the bill's total, its BPJS-covered part and the part the patient pays.
func (b PaidBill) Totals() (total, covered, payable int64) {
	for _, l := range b.Lines {
		total += l.Amount
		if l.Covered {
			covered += l.Amount
		}
	}
	return total, covered, total - covered
}

// Dx is one diagnosis snapshot.
type Dx struct {
	Code, Title string
	Primary     bool
}

// Bills is the consumer-side port to the billing module.
type Bills interface {
	PaidBetween(ctx context.Context, facilityID string, from, to time.Time) ([]PaidBill, error)
	PaidByIDs(ctx context.Context, facilityID string, ids []string) ([]PaidBill, error)
	OpenCount(ctx context.Context, facilityID string) (int, error)
	// Diagnoses returns the diagnoses of the bill's visit.
	Diagnoses(ctx context.Context, facilityID string, b PaidBill) ([]Dx, error)
}

// Feed is how another module (pharmacy, payouts, tax) contributes derived entries for [from, to). Each feed filters by facility itself.
type Feed interface {
	Entries(ctx context.Context, facilityID string, from, to time.Time) ([]Entry, error)
}

// Locks tells whether a month is locked against new postings. A nil Locks locks nothing.
type Locks interface {
	Locked(ctx context.Context, facilityID string, at time.Time) (bool, error)
}

// DayClose is a closed day.
type DayClose struct {
	ID                        string
	Date                      string
	ClosedAt                  time.Time
	ClosedByID, ClosedByName  string
	ExpectedCash, CountedCash int64
	Difference                int64
	Reason                    string
	Fees                      int64
	NeedsReview               bool
}

// Claim statuses and item kinds.
const (
	ClaimDraft     = "draft"
	ClaimSubmitted = "submitted"
	ClaimPaid      = "paid"
	KindBill       = "bill"
	KindPharmacy   = "pharmacy_sale"
)

// ClaimItem is one claimed item with its diagnosis snapshot.
type ClaimItem struct {
	Kind, ID, Label string
	Amount          int64
	Date            string
	Dx              []Dx
}

// Claim is a batch of BPJS-covered care.
type Claim struct {
	ID, Number          string
	From, To            string
	Items               []ClaimItem
	Total               int64
	Status              string
	Reference           string
	CreatedAt           time.Time
	SubmittedAt, PaidAt *time.Time
}

// Store persists what accounting stores. Every method filters by facility.
type Store interface {
	// Timezone returns the facility's IANA zone name.
	Timezone(ctx context.Context, facilityID string) (string, error)
	// ManualBetween returns stored entries (manual and reversals) with at in [from, to).
	ManualBetween(ctx context.Context, facilityID string, from, to time.Time) ([]Entry, error)
	// CreateEntry stores an entry (without id) and returns it with its id; ErrAlreadyReversed when e.Reverses is already reversed.
	CreateEntry(ctx context.Context, facilityID, by string, e Entry) (Entry, error)
	// ManualEntry returns one stored entry by its uuid part.
	ManualEntry(ctx context.Context, facilityID, id string) (Entry, error)
	// IsReversed reports whether the entry id already has a reversal.
	IsReversed(ctx context.Context, facilityID, entryID string) (bool, error)

	// CreateDayClose stores the close; ErrDayAlreadyClosed when the date has one.
	CreateDayClose(ctx context.Context, facilityID, by string, c DayClose) (DayClose, error)
	DayClose(ctx context.Context, facilityID, date string) (*DayClose, error)
	// DayClosesBetween lists closes with close_date in [from, to] (YYYY-MM-DD), newest first. after is a date cursor ("" for none).
	DayClosesBetween(ctx context.Context, facilityID, from, to, after string, limit int) ([]DayClose, error)

	// CreateClaim stores a draft with its items and number; ErrItemAlreadyClaimed when an item is in another claim.
	CreateClaim(ctx context.Context, facilityID, by string, c Claim, now time.Time) (Claim, error)
	Claim(ctx context.Context, facilityID, id string) (Claim, error)
	ListClaims(ctx context.Context, facilityID, status, cursor string, limit int) ([]Claim, error)
	// ClaimedItems returns the "kind:id" keys of every claimed item.
	ClaimedItems(ctx context.Context, facilityID string) (map[string]bool, error)
	Submit(ctx context.Context, facilityID, id string, at time.Time) (Claim, error)
	// MarkPaid moves a submitted claim to paid at paidAt (the posting date); ErrInvalidTransition otherwise.
	MarkPaid(ctx context.Context, facilityID, id, reference string, paidAt time.Time, check func(Claim) error) (Claim, error)
	// ClaimsPaidBetween lists the claims paid in [from, to).
	ClaimsPaidBetween(ctx context.Context, facilityID string, from, to time.Time) ([]Claim, error)
}

// Roles.
const (
	RoleAdmin   = "admin"
	RoleFinance = "finance"
)
