package domain

import (
	"context"
	"errors"
	"math"
	"time"
)

// Product errors.
var (
	ErrProductNotFound    = errors.New("product not found")
	ErrProductExists      = errors.New("product exists")
	ErrProductInUse       = errors.New("product in use")
	ErrControlledHasStock = errors.New("controlled flag cannot change while stock is on hand")
)

// Units a product is counted in.
var Units = map[string]bool{"bottle": true, "tablet": true, "capsule": true, "strip": true, "sachet": true, "tube": true, "inhaler": true, "vial": true, "box": true, "unit": true}

// Controlled kinds.
const (
	KindNarcotic     = "narcotic"
	KindPsychotropic = "psychotropic"
)

// Stock statuses.
const (
	StockOut = "out"
	StockLow = "low"
	StockOK  = "ok"
)

// StockStatus is `out` when nothing sellable is left, `low` below the minimum, else `ok`.
func StockStatus(sellable, minStock int) string {
	switch {
	case sellable <= 0:
		return StockOut
	case sellable < minStock:
		return StockLow
	default:
		return StockOK
	}
}

// MarginPct is (price - cost) / price in percent, to one decimal; ok=false without a cost or a price.
func MarginPct(price int64, cost *int64) (float64, bool) {
	if cost == nil || price <= 0 {
		return 0, false
	}
	return math.Round(float64(price-*cost)/float64(price)*1000) / 10, true
}

// Product is a catalogue entry. The stock fields are computed from the batches.
type Product struct {
	ID             string
	MedicineID     string
	Name           string
	Strength       string
	Group          string
	Unit           string
	Price          int64
	MinStock       int
	RxOnly         bool
	Active         bool
	Controlled     bool
	ControlledKind string
	Emergency      bool
	SupplierID     string
	SellableQty    int
	TotalQty       int
	NearestExpiry  string // YYYY-MM-DD or ""
	LatestCost     *int64
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// Status is the stock status of the product.
func (p Product) Status() string { return StockStatus(p.SellableQty, p.MinStock) }

// Person is a facility member shown as "who did it".
type Person struct{ ID, Name string }

// Quarantine marks a batch on hold.
type Quarantine struct {
	Reason string
	Since  time.Time
	By     Person
}

// Batch is a lot of a product on the shelf.
type Batch struct {
	ID          string
	ProductID   string
	ProductName string
	Strength    string
	BatchNo     string
	Expiry      string // YYYY-MM-DD
	DaysToExp   int
	Qty         int
	ReceivedAt  string // YYYY-MM-DD
	UnitCost    *int64
	Shelf       string
	Quarantine  *Quarantine
}

// ProductQuery selects a page ordered by lower(name), lower(strength), id.
type ProductQuery struct {
	Q          string
	Group      string
	Active     bool
	Controlled *bool
	Emergency  *bool
	RxOnly     *bool
	Status     string
	SupplierID string
	Limit      int
	Cursor     string // "lowername\x00lowerstrength\x00id"
	Today      string // the facility's date, YYYY-MM-DD: what "expired" means
}

// ProductStore persists products; every method filters by facility.
type ProductStore interface {
	ListProducts(ctx context.Context, facilityID string, q ProductQuery) ([]Product, error)
	GetProduct(ctx context.Context, facilityID, id, today string) (Product, error)
	// ProductBatches are the batches of a product with stock on hand, earliest expiry first.
	ProductBatches(ctx context.Context, facilityID, productID, today string) ([]Batch, error)
	CreateProduct(ctx context.Context, facilityID, userID string, p Product) (Product, error)
	// UpdateProduct replaces the product in one transaction and returns the new and the previous state. It refuses with
	// ErrControlledHasStock when `controlled` changes while batches hold stock.
	UpdateProduct(ctx context.Context, facilityID, id, today string, p Product) (updated, previous Product, err error)
	DeleteProduct(ctx context.Context, facilityID, id string) error
}
