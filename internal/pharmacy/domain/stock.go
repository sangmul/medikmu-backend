package domain

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"
)

// Stock errors.
var (
	ErrBatchNotFound       = errors.New("batch not found")
	ErrBatchEmpty          = errors.New("batch empty")
	ErrBatchAlreadyHeld    = errors.New("batch already held")
	ErrBatchNotHeld        = errors.New("batch not held")
	ErrBatchOnHold         = errors.New("batch on hold")
	ErrBatchExpired        = errors.New("batch expired")
	ErrBatchExpiryMismatch = errors.New("batch expiry mismatch")
	ErrBatchStateMismatch  = errors.New("batch quarantine state mismatch")
	ErrNoChange            = errors.New("no change")
	ErrWitnessRequired     = errors.New("controlled witness required")
)

// ExpiryWarnDays is the "expiring soon" window.
const ExpiryWarnDays = 90

// Movement types.
const (
	MoveReceive  = "receive"
	MoveDispense = "dispense"
	MoveSale     = "sale"
	MoveReturn   = "return"
	MoveWriteOff = "writeoff"
	MoveAdjust   = "adjust"
)

// MovementTypes is the set of valid types.
var MovementTypes = map[string]bool{MoveReceive: true, MoveDispense: true, MoveSale: true, MoveReturn: true, MoveWriteOff: true, MoveAdjust: true}

// Batch states a client may list.
const (
	StateActive       = "active"
	StateExpired      = "expired"
	StateExpiringSoon = "expiring_soon"
	StateQuarantined  = "quarantined"
	StateEmpty        = "empty"
)

// Movement is one row of the stock history.
type Movement struct {
	ID          string
	ProductID   string
	ProductName string
	BatchID     string
	BatchNo     string
	Type        string
	Qty         int
	Reason      string
	Ref         string
	UnitCost    *int64
	Witness     *Person
	By          Person
	At          time.Time
}

// BatchQuery selects a page of batches ordered by expiry, id.
type BatchQuery struct {
	ProductID  string
	State      string
	WithinDays int
	Q          string
	Limit      int
	Cursor     string // "expiry\x00id"
	Today      string
}

// MovementQuery selects a page of movements, newest first.
type MovementQuery struct {
	ProductID      string
	BatchNo        string
	Type           string
	Ref            string
	From, To       *time.Time // At >= From and At < To
	Q              string
	Limit          int
	Cursor         string // "at(RFC3339Nano)\x00id"
	HideControlled bool
}

// ReceiveInput is a manual stock receipt.
type ReceiveInput struct {
	ProductID, BatchNo, Expiry string
	Qty                        int
	UnitCost                   *int64
	Shelf, Reason              string
	WitnessID                  string
}

// StockSummary is the counters of GET /pharmacy/stock/summary.
type StockSummary struct {
	Products, Out, Low                  int
	ExpiringSoonBatches, ExpiredBatches int
	QuarantinedBatches                  int
	ValueAtCost                         int64
	CostUnknown                         bool
	ValueAtPrice                        int64
}

// StockStore persists batches and movements. Every change writes its movement in the same transaction.
type StockStore interface {
	// MemberRole is the role of a user in the facility ("" when not a member).
	MemberRole(ctx context.Context, facilityID, userID string) (string, error)
	// Witnesses lists the members who may witness a controlled-drug action (pharmacist, nurse, doctor) other than exceptUserID, by name.
	Witnesses(ctx context.Context, facilityID, exceptUserID string) ([]Witness, error)
	ListBatches(ctx context.Context, facilityID string, q BatchQuery) ([]Batch, error)
	GetBatch(ctx context.Context, facilityID, id, today string) (Batch, bool, error) // the bool is Product.Controlled
	Receive(ctx context.Context, facilityID, userID, today string, in ReceiveInput) (Batch, Movement, error)
	Adjust(ctx context.Context, facilityID, userID, batchID, today string, counted int, reason, witnessID string) (Batch, Movement, error)
	WriteOff(ctx context.Context, facilityID, userID, batchID, today, reason, witnessID string) (Batch, Movement, error)
	Hold(ctx context.Context, facilityID, userID, batchID, today, reason string) (Batch, error)
	Release(ctx context.Context, facilityID, userID, batchID, today string) (Batch, error)
	ListMovements(ctx context.Context, facilityID string, q MovementQuery) ([]Movement, error)
	StockSummary(ctx context.Context, facilityID, today string, warnDays int) (StockSummary, error)
	InventoryStore
}

// --- Inventory engine: what dispensing, sales, ER and ward medication call ---

// Line is a quantity of one product to take from stock.
type Line struct {
	ProductID string
	Name      string // for the shortage message only
	Qty       int
}

// Allocation is a quantity taken from one batch for one line.
type Allocation struct {
	Line      int // index of the request line
	ProductID string
	BatchID   string
	BatchNo   string
	Expiry    string
	Qty       int
	UnitCost  *int64
}

// Shortage names a product that cannot be served.
type Shortage struct {
	ProductID string
	Name      string
	Need      int
	Have      int
}

// ShortageError is returned when stock is short; nothing was changed.
type ShortageError struct{ Items []Shortage }

func (e *ShortageError) Error() string {
	return fmt.Sprintf("insufficient stock for %d product(s)", len(e.Items))
}

// ErrInsufficientStock matches a *ShortageError with errors.Is.
var ErrInsufficientStock = errors.New("insufficient stock")

// Is lets errors.Is(err, ErrInsufficientStock) work.
func (e *ShortageError) Is(target error) bool { return target == ErrInsufficientStock }

// DeductInput takes stock out. Type is dispense or sale; Ref is the prescription, sale or order number.
type DeductInput struct {
	Type  string
	Ref   string
	Lines []Line
	Today string
	// Reason is written on every movement (optional). WitnessID, when set, is booked as the witness of every line of a controlled
	// product (a ward dose has one product, so the caller sets it only for a controlled drug).
	Reason    string
	WitnessID string
}

// RestoreItem puts a quantity back on a specific batch (a return).
type RestoreItem struct {
	BatchID string
	Qty     int
}

// InventoryStore is the stock engine.
type InventoryStore interface {
	// Allocate plans FEFO without changing anything.
	Allocate(ctx context.Context, facilityID string, lines []Line, today string) ([]Allocation, error)
	// Deduct plans FEFO under row locks and writes the batches and the movements in one transaction.
	Deduct(ctx context.Context, facilityID, userID string, in DeductInput) ([]Allocation, error)
	// Restore adds a quantity back to batches and writes `return` movements.
	Restore(ctx context.Context, facilityID, userID, ref string, items []RestoreItem) error
}

// BatchStock is a batch as the planner sees it.
type BatchStock struct {
	ID       string
	BatchNo  string
	Expiry   string // YYYY-MM-DD
	Received string // YYYY-MM-DD
	Qty      int
	Held     bool
	UnitCost *int64
}

// Pick is a quantity planned from one batch.
type Pick struct {
	BatchID string
	BatchNo string
	Expiry  string
	Qty     int
	Cost    *int64
}

// PlanFEFO takes `need` from the batches first-expiry-first-out: batches with stock, not expired (expiry >= today) and not on hold, ordered by
// expiry then receipt date then id. It returns the picks and how much is missing (0 when served). The batches' quantities are not changed;
// the caller decrements its copy (see Remaining) so a second line for the same product is served from what is left.
func PlanFEFO(batches []BatchStock, need int, today string) (picks []Pick, short int) {
	live := make([]BatchStock, 0, len(batches))
	for _, b := range batches {
		if b.Qty > 0 && !b.Held && b.Expiry >= today {
			live = append(live, b)
		}
	}
	sort.SliceStable(live, func(i, j int) bool {
		a, b := live[i], live[j]
		if a.Expiry != b.Expiry {
			return a.Expiry < b.Expiry
		}
		if a.Received != b.Received {
			return a.Received < b.Received
		}
		return a.ID < b.ID
	})
	for _, b := range live {
		if need == 0 {
			break
		}
		take := min(b.Qty, need)
		picks = append(picks, Pick{BatchID: b.ID, BatchNo: b.BatchNo, Expiry: b.Expiry, Qty: take, Cost: b.UnitCost})
		need -= take
	}
	return picks, need
}

// Sellable is the quantity PlanFEFO could serve.
func Sellable(batches []BatchStock, today string) int {
	n := 0
	for _, b := range batches {
		if b.Qty > 0 && !b.Held && b.Expiry >= today {
			n += b.Qty
		}
	}
	return n
}

// BlendCost is the weighted average cost of old and new stock, rounded half up. A missing cost on either side yields the other.
func BlendCost(oldQty int, oldCost *int64, addQty int, newCost *int64) *int64 {
	switch {
	case oldCost == nil:
		return newCost
	case newCost == nil || oldQty+addQty == 0:
		return oldCost
	}
	total := int64(oldQty + addQty)
	v := (int64(oldQty)**oldCost + int64(addQty)**newCost + total/2) / total
	return &v
}

// Witness is a member who may witness a controlled-drug action.
type Witness struct{ ID, Name, Role string }
