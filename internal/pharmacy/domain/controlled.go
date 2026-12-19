package domain

import (
	"context"
	"errors"
	"sort"
	"time"
)

// Errors of the controlled-drug register.
var (
	ErrFormNotFound          = errors.New("form not found")
	ErrPOAlreadySent         = errors.New("order already sent")
	ErrFormSigned            = errors.New("form already signed")
	ErrSipaMissing           = errors.New("sipa missing")
	ErrNotControlledProduct  = errors.New("not a controlled product")
	ErrControlledOrderLocked = errors.New("controlled order cannot be edited")
	ErrCountWitnessRequired  = errors.New("count witness required")
	ErrWitnessSame           = errors.New("witness same as counter")
	ErrCountIncomplete       = errors.New("count incomplete")
	ErrCountNoBatch          = errors.New("no batch to book the count difference on")
)

// FormsUnsignedError is returned when a controlled order is sent before all its forms are signed.
type FormsUnsignedError struct{ Unsigned int }

func (e *FormsUnsignedError) Error() string { return "controlled order forms unsigned" }

// DifferenceUnexplainedError is a count line whose counted differs from expected and has no reason.
type DifferenceUnexplainedError struct{ ProductID string }

func (e *DifferenceUnexplainedError) Error() string { return "count difference unexplained" }

// Order-form rules "in force for your area": the number of copies per kind. One place, not data, until a region needs otherwise.
const (
	CopiesNarcotic     = 3
	CopiesPsychotropic = 2
)

// Form is one signed-in-ink order form (Surat Pesanan) of a controlled order.
type Form struct {
	ID         string
	Kind       string
	Number     string
	ProductIDs []string
	Copies     int
	SignedAt   *time.Time
	SignedBy   *Person
	SIPA       string
}

// FormPlan is a form to create for an order.
type FormPlan struct {
	Kind       string
	ProductIDs []string
	Copies     int
}

// PlanForms groups the lines of a controlled order: one form per narcotic, all psychotropics on one form.
func PlanForms(lines []LineInput, kindOf map[string]string) []FormPlan {
	var plans []FormPlan
	var psy []string
	for _, l := range lines {
		switch kindOf[l.ProductID] {
		case KindNarcotic:
			plans = append(plans, FormPlan{Kind: KindNarcotic, ProductIDs: []string{l.ProductID}, Copies: CopiesNarcotic})
		case KindPsychotropic:
			psy = append(psy, l.ProductID)
		}
	}
	if len(psy) > 0 {
		plans = append(plans, FormPlan{Kind: KindPsychotropic, ProductIDs: psy, Copies: CopiesPsychotropic})
	}
	return plans
}

// Stages of a controlled order, in order.
var Stages = []string{"choose", "sign", "send", "check", "delivered"}

// StageOf maps an order status to its stage.
func StageOf(status string, replied bool) string {
	switch status {
	case POReceived, POClosed:
		return "delivered"
	case POPartly:
		return "check"
	case POSent:
		if replied {
			return "check"
		}
		return "send"
	default:
		return "sign"
	}
}

// SipnapDue is the next SIPNAP deadline: the 10th of this month while today is on or before the 10th, else the 10th of next month.
func SipnapDue(today time.Time) time.Time {
	y, m, d := today.Date()
	if d > 10 {
		m++
	}
	return time.Date(y, m, 10, 0, 0, 0, 0, today.Location())
}

// SortedIDs returns the ids of a set in a stable order.
func SortedIDs(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// ControlledProduct is a controlled product with what is on the shelf.
type ControlledProduct struct {
	ProductID, Name, Strength, Unit, Kind string
	Balance                               int // everything on the shelf: expired and quarantined batches included
	LastCount                             *LastCount
}

// LastCount is the latest count line of a product.
type LastCount struct {
	At                time.Time
	Counted, Expected int
}

// BookRow is a movement of the stock book with the balance after it.
type BookRow struct {
	MovementID, Type, Ref, Reason, BatchNo, Product string
	At                                              time.Time
	Qty, Balance                                    int
	By, Witness                                     *Person
}

// StockBook is the register of one product.
type StockBook struct {
	Opening, Closing int
	Rows             []BookRow
}

// BookQuery windows the stock book.
type BookQuery struct {
	From, To *time.Time
	Limit    int
	AfterAt  *time.Time
	AfterID  string
}

// CountLine is one product of a daily count.
type CountLine struct {
	ProductID string
	Counted   int
	Reason    string
}

// CountResultLine adds what the server expected.
type CountResultLine struct {
	ProductID         string
	Expected, Counted int
	Reason            string
}

// Count is a recorded daily count.
type Count struct {
	ID          string
	At          time.Time
	By, Witness Person
	Differences int
	Lines       []CountResultLine
}

// CountQuery lists counts.
type CountQuery struct {
	From, To *time.Time
	Limit    int
	AfterAt  *time.Time
	AfterID  string
}

// FormPrint is the data to print a form.
type FormPrint struct {
	Form       Form
	PONumber   string
	Supplier   string
	Facility   string
	Pharmacist string
	Lines      []POLine
}

// ControlledStore persists the register.
type ControlledStore interface {
	ControlledProducts(ctx context.Context, facilityID string) ([]ControlledProduct, error)
	StockBook(ctx context.Context, facilityID, productID string, q BookQuery) (StockBook, error)
	// CreateCount books a count: expected is computed inside the transaction under row locks, each difference is a witnessed adjust movement.
	CreateCount(ctx context.Context, facilityID, userID, witnessID string, lines []CountLine) (Count, error)
	ListCounts(ctx context.Context, facilityID string, q CountQuery) ([]Count, error)
	SignForm(ctx context.Context, facilityID, userID, poID, formID, sipa string) (Form, error)
	FormPrint(ctx context.Context, facilityID, formID string) (FormPrint, error)
	// Sipa is the SIPA licence number on the practitioner's credentials ("" when none).
	Sipa(ctx context.Context, userID string) (string, error)
	// SipnapRows lists the movements of all controlled products in [from, to) with balances over the whole history.
	SipnapRows(ctx context.Context, facilityID string, from, to time.Time) ([]BookRow, error)
}
