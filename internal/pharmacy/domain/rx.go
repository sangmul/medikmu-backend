package domain

import "context"

// RxItem is one line of a prescription as the pharmacy needs it to plan stock. The prescriptions module owns the document;
// this is the narrow input of the dispense plan.
type RxItem struct {
	Name         string
	MedicineCode string // formulary code, when the line carries one
	Qty          *int   // the leading integer of the written quantity; nil when there is none
	Compound     bool   // mixed by hand: never matched to a product
}

// RxPlanLine is a matched line with what it takes.
type RxPlanLine struct {
	ProductID, Name, Strength, Unit string
	Qty                             int
	UnitPrice                       int64
	Controlled                      bool
}

// RxLow is a matched line that would leave the product under its minimum.
type RxLow struct {
	Name               string
	Sellable, Min, Qty int
}

// RxPlan is the dispense plan of a prescription. Expired and quarantined batches do not count.
type RxPlan struct {
	Lines     []RxPlanLine
	Shortages []Shortage
	Unmatched []string
	Lows      []RxLow
	Value     int64
}

// RxStore is the store side of the prescription checks.
type RxStore interface {
	// MatchProducts returns the active products matching a formulary code or a name (case-insensitive), with stock figures as of today.
	MatchProducts(ctx context.Context, facilityID, today string, codes, names []string) ([]Product, error)
	// SaveRxChecks stores the check snapshot of a verification.
	SaveRxChecks(ctx context.Context, facilityID, prescriptionID, userID string, snapshot []byte, forced string) error
}
