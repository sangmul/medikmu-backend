package domain

import (
	"errors"
	"fmt"
	"time"
)

// Sale states (derived from the returns, never stored).
const (
	StateComplete       = "complete"
	StatePartlyReturned = "partly_returned"
	StateReturned       = "returned"
)

// Return reason codes the client offers; any other text of at least 3 characters is taken as written.
var ReturnReasons = map[string]string{
	"rung_up_by_mistake": "Rung up by mistake",
	"wrong_medicine":     "Wrong medicine",
	"changed_mind":       "Customer changed their mind",
	"damaged_or_faulty":  "Damaged or faulty",
}

// Limits of a return.
const (
	MinReasonRunes = 3
	MaxReasonRunes = 100 // the movement reason is "Return: <reason>" within 120
	MaxCartLines   = 100
	MaxCartQty     = 10000
)

// Errors of counter sales and returns.
var (
	ErrCartEmpty           = errors.New("cart empty")
	ErrNothingToReturn     = errors.New("nothing to return")
	ErrItemNotOnSale       = errors.New("item not on sale")
	ErrNoBatchRecord       = errors.New("no batch record")
	ErrVisitBillSaleReturn = errors.New("visit bill sale cannot be returned here")
)

// ExceedsReturnableError names the product and how many units can still be returned.
type ExceedsReturnableError struct {
	ProductID string
	Max       int
}

func (e *ExceedsReturnableError) Error() string {
	return fmt.Sprintf("only %d can still be returned", e.Max)
}

// RxRequiredError lists cart products that need a prescription (rx-only or controlled).
type RxRequiredError struct{ ProductIDs []string }

func (e *RxRequiredError) Error() string { return "prescription required" }

// Returnable is how many units of a product can still be returned.
type Returnable struct {
	ProductID string
	Qty       int
}

// ReturnLine is a product and quantity of a return.
type ReturnLine struct {
	ProductID string
	Qty       int
}

// ReturnItem is a returned line at the sale price.
type ReturnItem struct {
	ProductID, Name string
	Qty             int
	Amount          int64
}

// ReturnInput is a return request.
type ReturnInput struct {
	Items     []ReturnLine
	Reason    string
	Restock   bool
	WitnessID string
}

// SaleReturn is a booked return.
type SaleReturn struct {
	ID      string
	At      time.Time
	ByID    string
	ByName  string
	Reason  string
	Restock bool
	Items   []ReturnItem
	Amount  int64
	Cost    int64
}

// CartProduct is a product as a counter cart needs it.
type CartProduct struct {
	ID         string
	Name       string
	Active     bool
	RxOnly     bool
	Controlled bool
}

// SaleQuery is GET /pharmacy/sales.
type SaleQuery struct {
	From, To, Source, Method, State, Q string // dates are in the facility's timezone
	Limit                              int
	CursorAt                           time.Time
	CursorID                           string
}

// SaleRow is a sale in the list.
type SaleRow struct {
	ID, Number, Source, RxNumber, Customer, Method, State, ServedBy string
	At                                                              time.Time
	Total, Value, Refunded                                          int64
}

// SaleTotals are the figures over the whole filtered set, not only the page.
type SaleTotals struct {
	Count          int
	Gross, Refunds int64
}

// StateOf derives the state of a sale from the units sold and returned.
func StateOf(sold, returned int, hasReturns bool) string {
	switch {
	case !hasReturns || returned == 0:
		return StateComplete
	case returned >= sold:
		return StateReturned
	default:
		return StatePartlyReturned
	}
}
