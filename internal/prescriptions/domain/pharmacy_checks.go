package domain

import (
	"context"
	"errors"
	"strings"
)

// The pharmacist's checks of a prescription (#60): the safety engine of #23 on the lines as the pharmacy received them, plus what only
// the pharmacy knows, its stock. The stock side is the pharmacy module's, reached through StockPlanner.

// Check levels.
const (
	CheckOK   = "ok"
	CheckWarn = "warn"
	CheckStop = "stop"
)

// MinForceReasonRunes is how long the pharmacist's reason to go on past a stop must be.
const MinForceReasonRunes = 5

// RxCheck is one line of the checklist.
type RxCheck struct {
	ID, Level, Title, Text string
}

// PlanItem is a prescription line as the stock planner needs it.
type PlanItem struct {
	Name, MedicineCode string
	Qty                *int
	Compound           bool
}

// PlanLine is a line matched to a product.
type PlanLine struct {
	ProductID, Name, Strength, Unit string
	Qty                             int
	UnitPrice                       int64
}

// PlanShortage is a product whose sellable stock does not cover the order.
type PlanShortage struct {
	ProductID, Name string
	Need, Have      int
}

// PlanLow is a product that would end under its minimum.
type PlanLow struct {
	Name               string
	Sellable, Min, Qty int
}

// DispensePlan is what handing the prescription over would take from stock.
type DispensePlan struct {
	Lines     []PlanLine
	Shortages []PlanShortage
	Unmatched []string
	Lows      []PlanLow
	Value     int64
}

// RxChecks is the checklist and the plan.
type RxChecks struct {
	Checks  []RxCheck
	HasStop bool
	Plan    DispensePlan
}

// StockPlanner is the port to the pharmacy module's stock: the plan of a prescription at a pharmacy, and the snapshot store.
type StockPlanner interface {
	Plan(ctx context.Context, pharmacyID string, items []PlanItem) (DispensePlan, error)
	SaveChecks(ctx context.Context, pharmacyID, prescriptionID, actorID string, checks []RxCheck, forcedReason string) error
}

// ChecksStopError means stop-level checks remain and the pharmacist gave no reason to go on.
type ChecksStopError struct{ Checks []RxCheck }

func (e *ChecksStopError) Error() string { return "the checks found a stop" }

// StockChangedError means stock no longer covers a prescription that was verified.
type StockChangedError struct{ Shortages []PlanShortage }

func (e *StockChangedError) Error() string { return "stock changed since verification" }

// ErrNumberRequired means a lookup came without a prescription number.
var ErrNumberRequired = errors.New("number required")

// NotReadyError is a pickup lookup of a prescription that is not ready for pickup.
type NotReadyError struct{ Status string }

func (e *NotReadyError) Error() string { return "not ready for pickup" }

// Count is how many units the line takes from stock: the explicit count, else the leading whole number of the written quantity
// ("1 bottle (60 mL)" is 1). Nil when there is none.
func (i Item) Count() *int {
	if i.QuantityCount != nil {
		return i.QuantityCount
	}
	q := strings.TrimSpace(i.Quantity)
	n, digits := 0, 0
	for _, r := range q {
		if r < '0' || r > '9' {
			break
		}
		if digits++; digits > 6 {
			return nil // not a quantity anyone prescribes
		}
		n = n*10 + int(r-'0')
	}
	if digits == 0 || n < 1 {
		return nil
	}
	return &n
}
