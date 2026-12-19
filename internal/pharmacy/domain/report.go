package domain

import (
	"context"
	"errors"
	"time"
)

// Limits and errors of the reports.
const (
	MaxReportDays     = 366
	MaxCSVRows        = 200_000
	TopProducts       = 8
	DefaultWithinDays = 90
)

// ErrRangeTooLarge is a report range of more than 366 days.
var ErrRangeTooLarge = errors.New("range too large")

// DayAmount is a day's net takings.
type DayAmount struct {
	Date   string
	Amount int64
}

// MethodAmount is the net takings of one payment method.
type MethodAmount struct {
	Method string
	Amount int64
}

// TopProduct is a best seller after returns.
type TopProduct struct {
	ProductID, Name, Strength string
	Units                     int
	Amount                    int64
}

// Report is GET /pharmacy/reports/summary. Money is integer rupiah; dates are in the facility's timezone.
type Report struct {
	From, To                  string
	Gross, Refunds, Revenue   int64
	Count                     int
	Average                   int64
	COGS                      int64
	CostMissing               bool
	GrossProfit               int64
	Margin                    *float64
	Losses                    int64
	LossesUnknown             bool
	RxRevenue, CounterRevenue int64
	BPJSClaim                 int64
	Units                     int
	ByDay                     []DayAmount
	ByMethod                  []MethodAmount
	Top                       []TopProduct
}

// ExpiryRow is a batch that is expired or about to be.
type ExpiryRow struct {
	ProductID, Name, Strength, BatchID, BatchNo, Expiry string
	Days, Qty                                           int
	Value                                               int64
	ValueAtCost                                         *int64
	Expired                                             bool
}

// ExpiryTotals are over every matching batch, not just the page.
type ExpiryTotals struct{ ExpiredValue, ExpiringValue int64 }

// GroupValue is the stock value of one product group.
type GroupValue struct {
	Group           string
	AtCost, AtPrice int64
}

// Valuation is GET /pharmacy/reports/stock-valuation.
type Valuation struct {
	AtCost      int64
	CostUnknown bool
	AtPrice     int64
	ByGroup     []GroupValue
}

// SaleLineRow is one row of the sales export: a sold line or a fee.
type SaleLineRow struct {
	Number, Source, RxNumber, Customer, Method, Medicine, Strength, BillingNote, ServedBy string
	At                                                                                    time.Time
	Qty, Returned                                                                         int
	UnitPrice, LineTotal                                                                  int64
	BPJS                                                                                  bool
}

// ReportStore is the read side of the reports: aggregates in SQL, nothing loaded whole.
type ReportStore interface {
	Summary(ctx context.Context, facilityID, from, to string) (Report, error)
	ExpiryRisk(ctx context.Context, facilityID, today string, withinDays, limit int, afterExpiry, afterID string) ([]ExpiryRow, ExpiryTotals, error)
	Valuation(ctx context.Context, facilityID, today string) (Valuation, error)
	// SalesLines calls fn for each exported row, oldest first, at most limit rows.
	SalesLines(ctx context.Context, facilityID, from, to string, limit int, fn func(SaleLineRow) error) error
}
