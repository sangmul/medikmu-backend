package domain

import (
	"context"
	"time"
)

// Clinic use: a clinic's own departments (the emergency room) take medicine from the in-house pharmacy stock. These types are what that
// engine adds to Deduct and Restore: a movement reason, the witness of a controlled product and the cost a return keeps.

// UseInput takes Qty of one product FEFO and books `dispense` movements with Ref, Reason and (controlled products) the witness.
type UseInput struct {
	ProductID string
	Name      string // for the shortage message only
	Qty       int
	Ref       string
	Reason    string
	WitnessID string
	Today     string
}

// UseReturn puts a quantity back on the batch it came from; UnitCost is the cost the original movement recorded.
type UseReturn struct {
	BatchID  string
	Qty      int
	UnitCost *int64
}

// ClinicUseStore is the part of the stock store the clinic departments use. It joins the transaction a caller carries in ctx
// (db.WithTx), so the caller's rows and the stock commit together.
type ClinicUseStore interface {
	DeductUse(ctx context.Context, facilityID, userID string, in UseInput) ([]Allocation, error)
	RestoreUse(ctx context.Context, facilityID, userID, ref, reason, witnessID string, items []UseReturn) error
}

// ClinicStockRow is one emergency product on the clinic shelf.
type ClinicStockRow struct {
	Product       Product
	ExpiredQty    int
	NearestExpiry string
	ExpiringSoon  bool
}

// ClinicBase reports a day from a date for the expiring-soon test.
func ClinicBase(today string, days int) string {
	t, err := time.Parse("2006-01-02", today)
	if err != nil {
		return today
	}
	return t.AddDate(0, 0, days).Format("2006-01-02")
}
