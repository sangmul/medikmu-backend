package domain

import (
	"context"
	"time"
)

// GroupAmount is the stock at cost of one product group.
type GroupAmount struct {
	Group  string
	Amount int64
}

// StockValuation is the shelf valued at batch cost for the books (accounting). A facility without stock has all zeros.
type StockValuation struct {
	Total                             int64
	Products, Batches, WithoutCost    int
	ByGroup                           []GroupAmount
	ExpiringAmount                    int64
	ExpiringProducts, ExpiringBatch30 int
}

// CountMove is a stock adjustment or write-off movement for the books.
type CountMove struct {
	ID, Product, Batch string
	At                 time.Time
	Qty                int
	UnitCost           *int64
}

// BooksStore is what accounting reads from the pharmacy stock, always for one facility.
type BooksStore interface {
	// StockValuation values live stock (qty > 0, not quarantined, not expired on today) at batch cost.
	StockValuation(ctx context.Context, facilityID, today string, warnDays int) (StockValuation, error)
	// CountMovements lists the adjust and writeoff movements dated in [from, to), oldest first.
	CountMovements(ctx context.Context, facilityID string, from, to time.Time) ([]CountMove, error)
	// ControlledBook reports whether the facility has controlled products and the time of its latest witnessed count in [from, to).
	ControlledBook(ctx context.Context, facilityID string, from, to time.Time) (hasControlled bool, lastCount *time.Time, err error)
}
