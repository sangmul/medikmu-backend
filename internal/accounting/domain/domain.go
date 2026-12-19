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
	ErrNotPrepared        = errors.New("month not prepared")
	ErrSamePerson         = errors.New("same person prepared and locks")
	ErrAlreadyPosted      = errors.New("stock movement already posted")
	ErrNoPharmacy         = errors.New("pharmacy not enabled")
	ErrUserNotFound       = errors.New("user not found")
	ErrPayoutNotFound     = errors.New("payout not found")
	ErrAlreadyPaid        = errors.New("payout already paid")
	ErrAlreadySetAside    = errors.New("month already set aside")
	ErrMonthNotEnded      = errors.New("month not ended")
	ErrNothingEarned      = errors.New("nothing earned")
	ErrSlipAlreadySent    = errors.New("slip already sent")
	ErrNoTaxID            = errors.New("no tax id")
	ErrNothingOwed        = errors.New("nothing owed")
	ErrTaxPaid            = errors.New("tax already paid")
	ErrAlreadyFiled       = errors.New("already filed")
	ErrNoEncryptionKey    = errors.New("tax id encryption key not configured")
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
	Label   string
	Amount  int64
	Covered bool
}

// PaidBill is a paid bill as the books see it.
type PaidBill struct {
	ID, Number, PatientName, PatientID, VisitID, Date string
	DoctorID                                          string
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
	// Locked reports whether the facility has locked the month that contains at.
	Locked(ctx context.Context, facilityID string, at time.Time) (bool, error)
	// MonthClose returns the month's close state (zero value with Month set when nothing was recorded yet).
	MonthClose(ctx context.Context, facilityID, month string) (MonthClose, error)
	// SetConfirmation ticks or unticks a manual check and clears the prepared state; ErrMonthLocked once locked.
	SetConfirmation(ctx context.Context, facilityID, month, check string, on bool) (MonthClose, error)
	// Prepare records the preparer; ErrMonthLocked once locked.
	Prepare(ctx context.Context, facilityID, month, by string, at time.Time) (MonthClose, error)
	// Lock locks the month if check approves the state read under the row lock; ErrMonthLocked when it already is.
	Lock(ctx context.Context, facilityID, month, by string, at time.Time, check func(MonthClose) error) (MonthClose, error)
	// PostStock stores e and marks the movements posted in one transaction; ErrAlreadyPosted when one was.
	PostStock(ctx context.Context, facilityID, by string, movementIDs []string, e Entry) (Entry, error)
	// PostedStock returns which of the movement ids are already posted.
	PostedStock(ctx context.Context, facilityID string, ids []string) (map[string]bool, error)
	// PayRules returns the saved rules; ok is false when none was saved (the caller applies defaults).
	PayRules(ctx context.Context, facilityID string) (rules PayRules, ok bool, err error)
	SavePayRules(ctx context.Context, facilityID, by string, r PayRules) (PayRules, error)
	// Doctors lists the facility's doctors; DoctorName returns one's name or ErrUserNotFound.
	Doctors(ctx context.Context, facilityID string) ([]Doctor, error)
	DoctorName(ctx context.Context, facilityID, userID string) (string, error)
	// CreatePayout stores the set-aside month; ErrAlreadySetAside when the doctor's month has one.
	CreatePayout(ctx context.Context, facilityID, by string, p Payout) (Payout, error)
	Payout(ctx context.Context, facilityID, id string) (Payout, error)
	// PayoutFor returns the doctor's payout for the month, nil when none.
	PayoutFor(ctx context.Context, facilityID, doctorID, month string) (*Payout, error)
	ListPayouts(ctx context.Context, facilityID string, f PayoutFilter) ([]Payout, error)
	// Pay records the payment once (ErrAlreadyPaid afterwards) after check approves the row read under its lock.
	Pay(ctx context.Context, facilityID, id, by string, at time.Time, check func(Payout) error) (Payout, error)
	// PayoutsTouching lists payouts accrued or paid in [from, to).
	PayoutsTouching(ctx context.Context, facilityID string, from, to time.Time) ([]Payout, error)
	TaxStore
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

// MonthClose is the close state of one month.
type MonthClose struct {
	Month                    string
	Confirmed                map[string]bool
	PreparedByID, PreparedBy string
	PreparedAt               *time.Time
	LockedByID, LockedBy     string
	LockedAt                 *time.Time
}

// Month checks.
const (
	CheckDays       = "days"
	CheckBank       = "bank"
	CheckPayouts    = "payouts"
	CheckSuppliers  = "suppliers"
	CheckStock      = "stock"
	CheckControlled = "controlled"
	CheckCosts      = "costs"
	CheckPPN        = "ppn"
)

// Movement is a stock count difference from the pharmacy module. UnitCost is nil when the batch has no cost.
type Movement struct {
	ID, Date, Product, Batch string
	Qty                      int
	UnitCost                 *int64
}

// Value is qty times unit cost (negative for a loss); 0 when unvalued.
func (m Movement) Value() int64 {
	if m.UnitCost == nil {
		return 0
	}
	return int64(m.Qty) * *m.UnitCost
}

// GroupValue is stock at cost of one product group.
type GroupValue struct {
	Group  string
	Amount int64
}

// StockValue is the shelf valuation from the pharmacy module.
type StockValue struct {
	Total                          int64
	Products, Batches, WithoutCost int
	ByGroup                        []GroupValue
	ExpiringAmount                 int64
	ExpiringProducts, Within30     int
}

// Inventory is the consumer-side port to the pharmacy module's inventory. A nil Inventory means the facility has none.
type Inventory interface {
	Value(ctx context.Context, facilityID string, asOf time.Time) (StockValue, error)
	// CountDifferences lists the stock count movements dated in [from, to) (posted or not; accounting filters).
	CountDifferences(ctx context.Context, facilityID string, from, to time.Time) ([]Movement, error)
	// ControlledSigned reports whether the controlled-drugs book of the month is signed, with a detail line.
	ControlledSigned(ctx context.Context, facilityID, month string) (bool, string, error)
}

// PayRules are the clinic-wide doctor pay rules. Shares and the tax rate are in basis points (7000 = 70.00 %).
type PayRules struct {
	ConsultBP, ProcedureBP, TaxBP int
	PayoutDay                     int
	Bank                          map[string]string
	UpdatedAt                     *time.Time
}

// DefaultPayRules apply until the admin saves rules: 70 % of consultations, 100 % of procedures, 2.5 % tax estimate, paid on the 5th.
func DefaultPayRules() PayRules {
	return PayRules{ConsultBP: 7000, ProcedureBP: 10000, TaxBP: 250, PayoutDay: 5, Bank: map[string]string{}}
}

// Doctor is a doctor of the facility.
type Doctor struct{ ID, Name string }

// Payout is a doctor's month set aside, with its payment once made.
type Payout struct {
	ID, DoctorID, DoctorName, Month string
	Earned, Tax, Net                int64
	AccruedAt                       time.Time
	AccruedByID, AccruedBy          string
	PaidAt                          *time.Time
	PaidByID, PaidBy                string
}

// PayoutFilter selects payouts of one facility, newest first.
type PayoutFilter struct {
	Month, DoctorID, Status, Cursor string
	Limit                           int
}

// Payout statuses.
const (
	PayoutSetAside = "set_aside"
	PayoutPaid     = "paid"
)

// RoleDoctor is the doctor role.
const RoleDoctor = "doctor"

// MonthNotEndedError is returned when something is attempted before the month's last day has passed.
type MonthNotEndedError struct{ Ends, From string }

func (e *MonthNotEndedError) Error() string { return "month not ended" }

// Tax rule ids.
const (
	RulePPh21Pay    = "pph21_pay"
	RulePPh21Return = "pph21_return"
	RuleSlips       = "slips"
	RuleAnnual      = "annual"
	RulePPN         = "ppn"
)

// TaxRule is a due-date rule as stored: nil fields fall back to the placeholder defaults. It carries no tax knowledge.
type TaxRule struct {
	ID         string
	DueDay     *int
	Month      *int
	Source     string
	Registered *bool
}

// TaxPayment is the PPh 21 held back for a month, paid to the tax office.
type TaxPayment struct {
	ID, Month, Reference string
	Amount               int64
	PaidAt               time.Time
	PaidByID, PaidBy     string
}

// TaxFiling marks a return as filed.
type TaxFiling struct {
	Key, Reference     string
	FiledAt            time.Time
	FiledByID, FiledBy string
}

// TaxSlip marks a doctor's yearly withholding slip as sent.
type TaxSlip struct {
	DoctorID string
	Year     int
	SentAt   time.Time
	SentBy   string
}

// TaxStore persists the tax center. Doctor tax IDs are user-level (shared with MyTax) and arrive sealed.
type TaxStore interface {
	TaxRules(ctx context.Context, facilityID string) ([]TaxRule, error)
	SaveTaxRule(ctx context.Context, facilityID, by string, r TaxRule) error
	// TaxIDs returns the sealed tax IDs of the given users (those without one are absent).
	TaxIDs(ctx context.Context, userIDs []string) (map[string][]byte, error)
	SetTaxID(ctx context.Context, userID string, sealed []byte) error
	DeleteTaxID(ctx context.Context, userID string) error
	// PayoutsOfMonths lists payouts whose month label is in [fromMonth, toMonth].
	PayoutsOfMonths(ctx context.Context, facilityID, fromMonth, toMonth string) ([]Payout, error)
	// CreateSlip records the slip once; ErrSlipAlreadySent afterwards.
	CreateSlip(ctx context.Context, facilityID, by, doctorID string, year int, at time.Time) (TaxSlip, error)
	SlipsOfYear(ctx context.Context, facilityID string, year int) (map[string]TaxSlip, error)
	// CreateTaxPayment records the month's payment once; ErrTaxPaid afterwards.
	CreateTaxPayment(ctx context.Context, facilityID, by string, p TaxPayment) (TaxPayment, error)
	TaxPaymentOf(ctx context.Context, facilityID, month string) (*TaxPayment, error)
	TaxPaymentsBetween(ctx context.Context, facilityID string, from, to time.Time) ([]TaxPayment, error)
	// Filings returns the filings whose key is in keys; ErrAlreadyFiled when CreateFiling meets one.
	Filings(ctx context.Context, facilityID string, keys []string) (map[string]TaxFiling, error)
	CreateFiling(ctx context.Context, facilityID, by string, f TaxFiling) (TaxFiling, error)
	DeleteFiling(ctx context.Context, facilityID, key string) (bool, error)
	Ticks(ctx context.Context, facilityID string, keys []string) (map[string]bool, error)
	SetTick(ctx context.Context, facilityID, by, key string, on bool) error
}
