// Package domain holds the pharmacy types (Phase 5): settings, suppliers and the shared rules the other pharmacy issues build on.
// Money is integer rupiah. No HTTP or SQL here.
package domain

import (
	"context"
	"errors"
	"time"
)

// Errors the use cases return.
var (
	ErrForbidden          = errors.New("forbidden")
	ErrNotEnabled         = errors.New("pharmacy not enabled")
	ErrSupplierNotFound   = errors.New("supplier not found")
	ErrSupplierExists     = errors.New("supplier exists")
	ErrSupplierInUse      = errors.New("supplier in use")
	ErrPharmacistRequired = errors.New("pharmacist required")
	ErrWitnessInvalid     = errors.New("witness invalid")
)

// ValidationError lists invalid fields.
type ValidationError struct{ Fields map[string]string }

func (e *ValidationError) Error() string { return "validation failed" }

// Facility kinds and pharmacy modes.
const (
	KindSoloDoctor  = "solo_doctor"
	KindPharmacy    = "pharmacy"
	ModeStandalone  = "standalone"
	ModeInClinic    = "in_clinic"
	BillingSeparate = "separate"
	BillingCombined = "combined"
)

// Settings are the facility's pharmacy settings. UpdatedAt is zero before the first save.
type Settings struct {
	FacilityID         string
	Mode               string
	Billing            string
	PharmacistRequired bool
	UpdatedAt          time.Time
}

// SettingsStore persists settings.
type SettingsStore interface {
	// FacilityKind returns the kind of the facility ("" when unknown).
	FacilityKind(ctx context.Context, facilityID string) (string, error)
	GetSettings(ctx context.Context, facilityID string) (billing string, required bool, updatedAt time.Time, found bool, err error)
	SaveSettings(ctx context.Context, facilityID, userID, billing string, required bool) (time.Time, error)
}

// Supplier is a PBF.
type Supplier struct {
	ID            string
	Name          string
	WhatsApp      string
	Contact       string
	CreditLimit   int64
	Verified      bool
	DiscountPct   float64
	DiscountAbove int64
	Outstanding   int64
	CreatedAt     time.Time
}

// SupplierQuery selects a page ordered by lower(name), id.
type SupplierQuery struct {
	Q        string
	Verified *bool
	Limit    int
	Cursor   string // "lowername\x00id"
}

// SupplierStore persists suppliers; every method filters by facility.
type SupplierStore interface {
	ListSuppliers(ctx context.Context, facilityID string, q SupplierQuery) ([]Supplier, error)
	GetSupplier(ctx context.Context, facilityID, id string) (Supplier, error)
	CreateSupplier(ctx context.Context, facilityID, userID string, s Supplier) (Supplier, error)
	UpdateSupplier(ctx context.Context, facilityID, id string, s Supplier) (Supplier, error)
	DeleteSupplier(ctx context.Context, facilityID, id string) error
}

// Store is everything the pharmacy service needs from persistence. Later pharmacy features add their store interface here.
type Store interface {
	SettingsStore
	SupplierStore
	ProductStore
	StockStore
	ProcurementStore
	ReceivingStore
	ControlledStore
	RxStore
	SaleStore
	ReportStore
	BooksStore
}
